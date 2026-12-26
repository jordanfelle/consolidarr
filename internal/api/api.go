// Package api serves the JSON API and the embedded web UI.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jordanfelle/consolidarr/internal/audit"
	"github.com/jordanfelle/consolidarr/internal/engine"
	"github.com/jordanfelle/consolidarr/internal/sonarr"
	"github.com/jordanfelle/consolidarr/internal/store"
)

type API struct {
	St             *store.Store
	Eng            *engine.Engine
	Web            fs.FS // built SPA (may be nil in dev)
	AuthDisabled   bool
	Version        string
	CookieSecure   string          // "", "auto" (follow the connection), "always" or "never"
	TrustedOrigins map[string]bool // extra origins accepted for writes (a proxy that rewrites Host)
	AllowedHosts   map[string]bool // optional Host allowlist (DNS-rebinding defence); nil allows any
	IPAllow        *IPAllow        // optional client address allowlist; nil allows any
	limiter        loginLimiter
}

func ok(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func created(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(v)
}

var codes = map[int]string{400: "bad_request", 401: "unauthorized", 404: "not_found", 409: "conflict", 422: "invalid", 502: "upstream_error", 500: "internal"}

// fail writes the one error shape every endpoint uses: {"error": "...", "code": "..."}.
func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	c := codes[code]
	if c == "" {
		c = "error"
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": c})
}

// decode reads a JSON body (max 1 MiB), rejecting unknown fields so typos are not silently ignored.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		fail(w, 400, "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

type route struct {
	Method, Path string
	H            http.HandlerFunc
	Public       bool
}

// Routes is the single source of truth for the API surface; openapi.json must document every entry
// (enforced by a test).
func (a *API) Routes() []route {
	return []route{
		{"GET", "/api/auth/me", a.me, true},
		{"POST", "/api/auth/setup", a.setup, true},
		{"POST", "/api/auth/login", a.login, true},
		{"POST", "/api/auth/logout", a.logout, true},
		{"POST", "/api/auth/logout-all", a.logoutAll, false},
		{"GET", "/healthz", func(w http.ResponseWriter, r *http.Request) { ok(w, map[string]string{"status": "ok"}) }, true},
		{"GET", "/api/openapi.json", a.openapi, true},
		{"GET", "/api/docs", a.docs, true},

		{"GET", "/api/instances", a.listInstances, false},
		{"POST", "/api/instances", a.saveInstance, false},
		{"POST", "/api/instances/test", a.testInstance, false},
		{"GET", "/api/instances/{id}", a.getInstance, false},
		{"PUT", "/api/instances/{id}", a.saveInstance, false},
		{"DELETE", "/api/instances/{id}", a.deleteInstance, false},
		{"POST", "/api/instances/{id}/scan", a.scan, false},
		{"POST", "/api/scan", a.scanAll, false},

		{"GET", "/api/seasons", a.seasons, false},
		{"GET", "/api/seasons/{inst}/{series}/{season}", a.season, false},
		{"GET", "/api/seasons/{inst}/{series}/{season}/candidates", a.candidates, false},
		{"POST", "/api/seasons/{inst}/{series}/{season}/grab", a.grab, false},

		{"GET", "/api/jobs", a.jobs, false},
		{"GET", "/api/jobs/{id}", a.job, false},
		{"POST", "/api/jobs/{id}/retry", a.retryJob, false},
		{"POST", "/api/jobs/{id}/reject", a.rejectJob, false},
		{"POST", "/api/jobs/{id}/approve", a.approve, false},
		{"GET", "/api/jobs/{id}/screen", a.screenResult, false},
		{"GET", "/api/jobs/{id}/screen/frames/{n}", a.screenFrame, false},
		{"GET", "/api/jobs/{id}/review", a.reviewPlan, false},
		{"POST", "/api/jobs/{id}/review/approve", a.reviewApprove, false},
		{"DELETE", "/api/jobs/{id}", a.deleteJob, false},

		{"GET", "/api/settings", func(w http.ResponseWriter, r *http.Request) { ok(w, a.St.Settings()) }, false},
		{"PUT", "/api/settings", a.putSettings, false},
		{"GET", "/api/indexers", a.indexers, false},
		{"GET", "/api/metrics", a.metrics, false},
		{"GET", "/api/attention", a.attention, false},
		{"POST", "/api/attention/{inst}/{series}/{season}/adopt", a.adopt, false},
		{"POST", "/api/attention/{inst}/{series}/{season}/retry", a.retryImport, false},
		{"POST", "/api/attention/{inst}/{series}/{season}/remove", a.removePack, false},
		{"GET", "/api/events", a.events, false},
		{"GET", "/api/status", a.status, false},
		{"POST", "/api/engine/run", a.runNow, false},
		{"GET", "/api/engine/once", func(w http.ResponseWriter, r *http.Request) { ok(w, a.Eng.Once()) }, false},
		{"POST", "/api/engine/once", a.startOnce, false},
		{"POST", "/api/engine/once/cancel", a.cancelOnce, false},

		{"GET", "/api/keys", a.listKeys, false},
		{"POST", "/api/keys", a.createKey, false},
		{"DELETE", "/api/keys/{id}", a.deleteKey, false},
	}
}

func (a *API) Handler() http.Handler {
	m := http.NewServeMux()
	for _, rt := range a.Routes() {
		h := rt.H
		if !rt.Public {
			h = a.guard(h)
		}
		m.HandleFunc(rt.Method+" "+rt.Path, h)
	}
	if a.Web != nil {
		m.Handle("/", spa(a.Web))
	}
	return a.IPAllow.Wrap(a.browserGuard(m))
}

// spa serves static files and falls back to index.html for client-side routes.
func spa(root fs.FS) http.Handler {
	files := http.FileServer(http.FS(root))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(root, p); err != nil {
			r.URL.Path = "/"
		}
		files.ServeHTTP(w, r)
	})
}

type instanceView struct {
	store.Instance
	Scanning bool   `json:"scanning"`
	LastScan int64  `json:"lastScan"`
	Health   string `json:"health"`
}

func (a *API) listInstances(w http.ResponseWriter, r *http.Request) {
	insts, err := a.St.Instances()
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	out := []instanceView{}
	for _, i := range insts {
		i.APIKey = "" // never send keys back to the browser
		ls, _ := strconv.ParseInt(a.St.KV("lastScan:"+strconv.FormatInt(i.ID, 10)), 10, 64)
		out = append(out, instanceView{i, a.Eng.Scanning(i.ID), ls, a.Eng.HealthOf(i.ID)})
	}
	ok(w, out)
}

// instanceInput is the writable subset of an instance (read-only fields like health are ignored by design).
type instanceInput struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	APIKey   string `json:"apiKey"`
	PathFrom string `json:"pathFrom"`
	PathTo   string `json:"pathTo"`
	Enabled  *bool  `json:"enabled"`
}

func (a *API) saveInstance(w http.ResponseWriter, r *http.Request) {
	var in instanceInput
	raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if json.Unmarshal(raw, &in) != nil { // lenient: the UI echoes back server-computed fields on edit
		fail(w, 400, "invalid JSON body")
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		fail(w, 422, "name and an http(s) url are required")
		return
	}
	if err := sonarr.ValidateURL(in.URL); err != nil {
		fail(w, 422, err.Error())
		return
	}
	i := store.Instance{Name: in.Name, URL: strings.TrimRight(in.URL, "/"), APIKey: in.APIKey, PathFrom: in.PathFrom, PathTo: in.PathTo, Enabled: in.Enabled == nil || *in.Enabled}
	isNew := r.PathValue("id") == ""
	if !isNew {
		i.ID, _ = strconv.ParseInt(r.PathValue("id"), 10, 64)
		old, err := a.St.Instance(i.ID)
		if err != nil {
			fail(w, 404, "no such instance")
			return
		}
		if i.APIKey == "" && i.URL != old.URL { // a stored key is only ever sent to the URL it was saved for
			fail(w, 422, "apiKey required when the URL changes")
			return
		}
	} else if i.APIKey == "" {
		fail(w, 422, "apiKey required")
		return
	}
	id, err := a.St.SaveInstance(i)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	if isNew {
		created(w, map[string]int64{"id": id})
		return
	}
	ok(w, map[string]int64{"id": id})
}

func (a *API) getInstance(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	i, err := a.St.Instance(id)
	if err != nil {
		fail(w, 404, "no such instance")
		return
	}
	i.APIKey = ""
	ls, _ := strconv.ParseInt(a.St.KV("lastScan:"+r.PathValue("id")), 10, 64)
	ok(w, instanceView{i, a.Eng.Scanning(id), ls, a.Eng.HealthOf(id)})
}

func (a *API) deleteInstance(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := a.Eng.DeleteInstance(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrJobBusy) {
			fail(w, 409, err.Error())
			return
		}
		fail(w, 500, err.Error())
		return
	}
	ok(w, map[string]bool{"ok": true})
}

func (a *API) testInstance(w http.ResponseWriter, r *http.Request) {
	var i store.Instance
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&i)
	if i.APIKey == "" && i.ID != 0 {
		if old, err := a.St.Instance(i.ID); err == nil {
			if strings.TrimRight(i.URL, "/") != old.URL {
				fail(w, 422, "apiKey required when the URL changes")
				return
			}
			i.APIKey = old.APIKey
		}
	}
	if err := sonarr.ValidateURL(i.URL); err != nil {
		fail(w, 422, err.Error())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	v, err := sonarr.New(i.URL, i.APIKey).Status(ctx)
	if err != nil {
		fail(w, 502, testError(err))
		return
	}
	ok(w, map[string]string{"version": v})
}

func (a *API) scan(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	inst, err := a.St.Instance(id)
	if err != nil {
		fail(w, 404, "no such instance")
		return
	}
	if a.Eng.Scanning(id) {
		fail(w, 409, "scan already running")
		return
	}
	safeGo("scan "+inst.Name, func() {
		if err := a.Eng.ScanInstance(context.Background(), inst); err != nil {
			a.St.Event("error", "scan "+inst.Name+": "+err.Error())
		}
	})
	w.WriteHeader(http.StatusAccepted)
	ok(w, map[string]bool{"started": true})
}

func (a *API) seasons(w http.ResponseWriter, r *http.Request) {
	qv := r.URL.Query()
	inst, _ := strconv.ParseInt(qv.Get("inst"), 10, 64)
	set := a.St.Settings()
	minFiles, _ := strconv.Atoi(qv.Get("minFiles"))
	if minFiles == 0 {
		minFiles = set.MinFiles
	}
	anime := qv.Get("anime") // "" = settings default, "all", "only", "hide"
	switch anime {
	case "":
		if !set.IncludeAnime {
			anime = "hide"
		}
	case "all":
		anime = ""
	case "only", "hide":
	default:
		fail(w, 422, "anime must be one of: all, only, hide")
		return
	}
	dub := qv.Get("dub") == "1"
	if dub {
		anime = "only"
	}
	rows, err := a.St.Seasons(store.SeasonQuery{InstID: inst, FlaggedOnly: qv.Get("flagged") != "0" && !dub, Anime: anime, Search: qv.Get("q"), MinFiles: minFiles, DubWanted: dub})
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	switch qv.Get("sort") {
	case "", "score":
		sortSeasons(rows)
	case "title":
		sort.SliceStable(rows, func(i, j int) bool { return strings.ToLower(rows[i].Title) < strings.ToLower(rows[j].Title) })
	case "files":
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Files > rows[j].Files })
	case "size":
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].GB > rows[j].GB })
	default:
		fail(w, 422, "sort must be one of: score, title, files, size")
		return
	}
	total := len(rows)
	off, _ := strconv.Atoi(qv.Get("offset"))
	lim, _ := strconv.Atoi(qv.Get("limit"))
	if off < 0 || off > total {
		off = 0
	}
	rows = rows[off:]
	if lim <= 0 || lim > 1000 {
		lim = 100
	}
	if len(rows) > lim {
		rows = rows[:lim]
	}
	ok(w, map[string]any{"total": total, "offset": off, "limit": lim, "seasons": rows})
}

func (a *API) season(w http.ResponseWriter, r *http.Request) {
	_, s, err := a.lookup(r)
	if err != nil {
		fail(w, 404, "season not found")
		return
	}
	ok(w, s)
}

func (a *API) lookup(r *http.Request) (store.Instance, audit.Season, error) {
	iid, _ := strconv.ParseInt(r.PathValue("inst"), 10, 64)
	sid, _ := strconv.Atoi(r.PathValue("series"))
	sn, _ := strconv.Atoi(r.PathValue("season"))
	inst, err := a.St.Instance(iid)
	if err != nil {
		return inst, audit.Season{}, err
	}
	rows, err := a.St.Seasons(store.SeasonQuery{InstID: iid, MinFiles: 1})
	if err != nil {
		return inst, audit.Season{}, err
	}
	for _, s := range rows {
		if s.SeriesID == sid && s.Season == sn {
			return inst, s, nil
		}
	}
	return inst, audit.Season{}, store.ErrNotFound
}

func (a *API) candidates(w http.ResponseWriter, r *http.Request) {
	inst, s, err := a.lookup(r)
	if err != nil {
		fail(w, 404, "season not found")
		return
	}
	c, err := a.Eng.Candidates(r.Context(), inst, s)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	ok(w, c)
}

func (a *API) grab(w http.ResponseWriter, r *http.Request) {
	inst, s, err := a.lookup(r)
	if err != nil {
		fail(w, 404, "season not found")
		return
	}
	var b struct {
		GUID      string  `json:"guid"`
		IndexerID int     `json:"indexerId"`
		Title     string  `json:"title"`
		SizeGB    float64 `json:"sizeGB"`
		Indexer   string  `json:"indexer"`
		Force     bool    `json:"force"`
	}
	if !decode(w, r, &b) {
		return
	}
	if b.GUID == "" {
		fail(w, 422, "guid required")
		return
	}
	// Only a release Sonarr lists for this season right now can be grabbed, and its title, size and indexer come from
	// Sonarr's record, not the request: they drive how the download is recognised later. A release with blocking
	// rejections, or lower in quality than the files being replaced, needs an explicit force.
	cands, err := a.Eng.Candidates(r.Context(), inst, s)
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	var pick *engine.Candidate
	for i := range cands {
		if cands[i].GUID == b.GUID {
			pick = &cands[i]
			break
		}
	}
	if pick == nil {
		fail(w, 409, "that release is not in this season's current candidate list; refresh the list and try again")
		return
	}
	if !b.Force {
		if len(pick.Blocking) > 0 {
			fail(w, 409, "needs force: Sonarr would reject it ("+pick.Blocking[0]+")")
			return
		}
		cur := s.CurRank
		if fresh, err := a.Eng.CurrentRank(r.Context(), inst, s); err == nil {
			cur = fresh // the stored value is from the last scan; the files may have changed since
		}
		lower := pick.Quality.Rank() < cur
		if pick.Kind == "dub" { // a dub may come from a lower source, never a lower resolution
			lower = pick.Quality.Quality.Resolution < cur/10
		}
		if lower {
			fail(w, 409, "needs force: it is lower quality than the files it would replace")
			return
		}
	}
	id, err := a.Eng.Grab(r.Context(), inst, s, pick.GUID, pick.IndexerID, pick.Title, float64(pick.Size)/1e9, pick.Indexer, pick.Kind)
	if err == store.ErrDuplicate {
		fail(w, 409, err.Error())
		return
	}
	if err != nil {
		fail(w, 502, err.Error())
		return
	}
	created(w, map[string]int64{"jobId": id})
}

func (a *API) jobs(w http.ResponseWriter, r *http.Request) {
	js, err := a.St.Jobs(r.URL.Query().Get("active") == "1", 500)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	ok(w, js)
}

// runNow triggers a scheduler cycle immediately. It refuses (409) while the scheduler is off instead of
// reporting success for something that would do nothing.
func (a *API) runNow(w http.ResponseWriter, r *http.Request) {
	if !a.St.Settings().SchedulerEnabled {
		fail(w, 409, "the scheduler is off: enable it in Settings and save first")
		return
	}
	a.Eng.RunNow()
	w.WriteHeader(http.StatusAccepted)
	ok(w, map[string]bool{"started": true})
}

// startOnce begins a bounded one-off run; it works whether or not the scheduler is enabled.
func (a *API) startOnce(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Limit int `json:"limit"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Limit < 1 || in.Limit > 500 {
		fail(w, 422, "limit must be between 1 and 500")
		return
	}
	insts, _ := a.St.Instances()
	enabled := false
	for _, i := range insts {
		enabled = enabled || i.Enabled
	}
	if !enabled {
		fail(w, 422, "add and enable a Sonarr instance first")
		return
	}
	if err := a.Eng.StartOnce(in.Limit); err != nil {
		fail(w, 409, err.Error())
		return
	}
	w.WriteHeader(http.StatusAccepted)
	ok(w, a.Eng.Once())
}

func (a *API) cancelOnce(w http.ResponseWriter, r *http.Request) {
	a.Eng.CancelOnce()
	ok(w, a.Eng.Once())
}

func (a *API) job(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	js, _ := a.St.Jobs(false, 100000)
	for _, j := range js {
		if j.ID == id {
			ok(w, j)
			return
		}
	}
	fail(w, 404, "no such job")
}

// reviewJob loads a job and its instance for the review endpoints.
func (a *API) reviewJob(w http.ResponseWriter, r *http.Request) (store.Job, store.Instance, bool) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	j, err := a.St.Job(id)
	if err != nil {
		fail(w, 404, "no such job")
		return store.Job{}, store.Instance{}, false
	}
	inst, err := a.St.Instance(j.InstID)
	if err != nil {
		fail(w, 404, "instance gone")
		return store.Job{}, store.Instance{}, false
	}
	return j, inst, true
}

// reviewPlan previews how a parked relabelled pack would be imported (changes nothing).
func (a *API) reviewPlan(w http.ResponseWriter, r *http.Request) {
	j, inst, good := a.reviewJob(w, r)
	if !good {
		return
	}
	plan, _, _, err := a.Eng.PlanReview(r.Context(), inst, j)
	if err != nil {
		failReview(w, err)
		return
	}
	ok(w, plan)
}

// reviewApprove imports a parked relabelled pack the human has looked at (see Engine.ApproveReview).
func (a *API) reviewApprove(w http.ResponseWriter, r *http.Request) {
	j, inst, good := a.reviewJob(w, r)
	if !good {
		return
	}
	token := r.URL.Query().Get("token")
	if token == "" {
		fail(w, 400, "token is required: it identifies the plan you reviewed (GET /api/jobs/{id}/review)")
		return
	}
	if err := a.Eng.ApproveReview(r.Context(), inst, j, token); err != nil {
		failReview(w, err)
		return
	}
	ok(w, map[string]bool{"ok": true})
}

// failReview answers 409 for a refusal about the pack or job and 502 for an outage of Sonarr or qBittorrent.
func failReview(w http.ResponseWriter, err error) {
	var se *engine.ReviewStateError
	if errors.As(err, &se) {
		fail(w, 409, err.Error())
		return
	}
	fail(w, 502, err.Error())
}

func (a *API) approve(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	js, _ := a.St.Jobs(false, 5000)
	for _, j := range js {
		if j.ID != id {
			continue
		}
		if j.Status == "holding" && strings.HasPrefix(j.Message, "promo check:") {
			if err := a.Eng.ApproveScreen(r.Context(), id, r.URL.Query().Get("screen")); err != nil {
				fail(w, 409, err.Error())
				return
			}
			ok(w, map[string]bool{"ok": true})
			return
		}
		if j.Status != "ready" {
			fail(w, 409, "only verified 'ready' jobs can be approved")
			return
		}
		inst, err := a.St.Instance(j.InstID)
		if err != nil {
			fail(w, 404, "instance gone")
			return
		}
		if err := a.Eng.Approve(r.Context(), inst, j); err != nil {
			fail(w, 502, err.Error())
			return
		}
		ok(w, map[string]bool{"ok": true})
		return
	}
	fail(w, 404, "no such job")
}

// screenResult shows what the promo check found for a job.
func (a *API) screenResult(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	res := a.Eng.Screen(id)
	if _, err := a.St.Job(id); err != nil || res == nil {
		fail(w, 404, "no promo check result for this job")
		return
	}
	res.Fingerprint = res.Token() // what an approval must quote back
	res.Samples, res.Title, res.Done, res.Attempts, res.RetryAt, res.Model, res.Pack = nil, "", nil, 0, 0, "", ""
	ok(w, res)
}

// screenFrame serves one flagged frame. It takes only numbers, so no path ever comes from the request.
func (a *API) screenFrame(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	n, err := strconv.Atoi(r.PathValue("n"))
	img, found := a.Eng.ScreenFrame(id, n)
	if _, jerr := a.St.Job(id); err != nil || jerr != nil || !found {
		fail(w, 404, "no such frame")
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(img)
}

func (a *API) deleteJob(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err := a.Eng.DeleteJob(r.Context(), id, r.URL.Query().Get("force") == "1"); err != nil {
		if errors.Is(err, store.ErrJobBusy) || errors.Is(err, store.ErrJobNeedsForce) {
			fail(w, 409, err.Error())
			return
		}
		fail(w, 500, err.Error())
		return
	}
	ok(w, map[string]bool{"ok": true})
}

func (a *API) putSettings(w http.ResponseWriter, r *http.Request) {
	s := a.St.Settings()
	if !decode(w, r, &s) {
		return
	}
	if s.MaxInflight < 1 || s.MaxInflight > 200 || s.CycleMinutes < 1 || s.ScanHours < 1 || s.MinFiles < 2 || s.MaxPackGB < 0 {
		fail(w, 422, "maxInflight 1-200, cycleMinutes >= 1, scanHours >= 1, minFiles >= 2 and maxPackGB >= 0 (0 = no size limit) are required")
		return
	}
	s.ScreenURL, s.ScreenModel = strings.TrimSpace(s.ScreenURL), strings.TrimSpace(s.ScreenModel)
	if u, err := url.Parse(s.ScreenURL); s.ScreenURL != "" && (err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "") {
		fail(w, 422, "screenUrl must be an http(s) URL, or empty to turn the check off")
		return
	}
	if s.ScreenTimeoutSec < 1 || s.ScreenTimeoutSec > 3600 {
		fail(w, 422, "screenTimeoutSec must be 1-3600")
		return
	}
	if err := a.St.SaveSettings(s); err != nil {
		fail(w, 500, err.Error())
		return
	}
	ok(w, s)
}

func (a *API) events(w http.ResponseWriter, r *http.Request) {
	ev, err := a.St.Events(300)
	if err != nil {
		fail(w, 500, err.Error())
		return
	}
	ok(w, ev)
}

func (a *API) status(w http.ResponseWriter, r *http.Request) {
	act, _ := a.St.Jobs(true, 1000)
	all, _ := a.St.Seasons(store.SeasonQuery{FlaggedOnly: true, MinFiles: a.St.Settings().MinFiles, Anime: "hide"})
	ani, _ := a.St.Seasons(store.SeasonQuery{FlaggedOnly: true, MinFiles: a.St.Settings().MinFiles, Anime: "only"})
	ok(w, map[string]any{"active": len(act), "flaggedTV": len(all), "flaggedAnime": len(ani), "settings": a.St.Settings(), "once": a.Eng.Once()})
}

func sortSeasons(rows []audit.Season) {
	sort.SliceStable(rows, func(i, j int) bool {
		ai, bj := rows[i].SeriesType == "anime", rows[j].SeriesType == "anime"
		if ai != bj {
			return !ai
		}
		return rows[i].Score > rows[j].Score
	})
}
