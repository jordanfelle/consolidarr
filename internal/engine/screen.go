// Screening for baked-in channel idents, promos, ads and watermarks (opt-in: Settings.ScreenURL).
//
// A release name, a quality label and ffprobe cannot see what is burned into the picture, so one file per release group
// per season is sampled near its start and each frame is shown to a vision model. A finding holds the job until the
// user approves or rejects it, and so does any failure to check (a check that could not be made is not a pass). The
// result is kept in the store, so a restart does not forget a hold or an approval.
package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jordanfelle/consolidarr/internal/sonarr"
	"github.com/jordanfelle/consolidarr/internal/store"
)

const screenPrompt = `This is one frame from the start of a TV episode. Pick the one best description.
A = a TV channel or network logo shown large, as a channel ident or bumper card (for example MTV, Comedy Central, HISTORY, FOX, USA)
B = a picture from a show with a small channel logo, watermark or age-rating box in a corner
C = a promo or advert with text telling the viewer what to watch
D = none of these: an ordinary scene, black screen, show title, studio logo, or content warning
Answer with the letter, then what logo or text you see.`

// screenMessage starts the message of every job held by this check; the UI offers its review dialog on it.
const screenMessage = "promo check: "

const (
	screenDefaultTimeout = 120 * time.Second // per model request
	screenFrameTimeout   = time.Minute
	screenMaxFrames      = 24 // frame images kept per job
	screenFormats        = "matroska,webm,mov,mp4,m4a,3gp,3g2,mj2,mpegts,mpeg,avi,asf,flv,ogg"
	screenNote           = " | " // separates the finding from where the torrent is
)

var (
	screenJobTimeout = 20 * time.Minute // one attempt at all of a job's frames
	screenRetryBase  = time.Minute      // after a failure, doubling up to screenRetryMax
	screenRetryMax   = 6 * time.Hour
)

var screenTimes = []float64{1.5, 5, 10, 15}

// ScreenFinding is one flagged frame.
type ScreenFinding struct {
	File   string  `json:"file"`
	At     float64 `json:"at"` // seconds from the start
	Answer string  `json:"answer"`
	Frame  bool    `json:"frame"` // the frame image was kept
}

// ScreenResult is the stored state of a job's check.
type ScreenResult struct {
	Status      string          `json:"status"` // running, clean, flagged or error
	Approved    bool            `json:"approved"`
	Error       string          `json:"error,omitempty"`
	Findings    []ScreenFinding `json:"findings"`
	Fingerprint string          `json:"fingerprint,omitempty"` // stored: of the model settings and sampled files; served: of what is shown
	Samples     []string        `json:"samples,omitempty"`
	Title       string          `json:"title,omitempty"`
	Done        map[string]bool `json:"done,omitempty"` // frames already judged, so a restart or retry carries on
	Attempts    int             `json:"attempts,omitempty"`
	RetryAt     int64           `json:"retryAt,omitempty"`
	Model       string          `json:"model,omitempty"` // the server and model that judged it
	Pack        string          `json:"pack,omitempty"`  // names and sizes of the sampled files; "" when they could not be read
}

func (r *ScreenResult) pending() bool { return r != nil && !r.Approved && r.Status != "clean" }

// Token identifies exactly what a user is shown, so an approval cannot apply to findings they never saw.
func (r *ScreenResult) Token() string {
	b, _ := json.Marshal([]any{r.Fingerprint, r.Status, r.Error, r.Findings, r.Attempts})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (r *ScreenResult) message() string {
	const next = ". Nothing was imported or deleted. Check it, then approve to continue or reject the pack"
	switch r.Status {
	case "running":
		return screenMessage + "still running. Nothing was imported or deleted; the job carries on by itself if nothing is found"
	case "error":
		return screenMessage + "could not be completed (" + r.Error + ")" + next + "; it is also retried by itself, and Retry now does so at once"
	}
	var parts []string
	for _, f := range r.Findings[:min(len(r.Findings), 3)] {
		parts = append(parts, fmt.Sprintf("%s at %gs: %s", filepath.Base(f.File), f.At, f.Answer))
	}
	return fmt.Sprintf("%sflagged %d frames (%s)%s", screenMessage, len(r.Findings), strings.Join(parts, "; "), next)
}

// screenFile is a pack file the import would bring in.
type screenFile struct {
	Path   string
	Season int
	Group  string
}

func screenKey(id int64) string             { return fmt.Sprintf("screen:%d", id) }
func screenFrameKey(id int64, n int) string { return fmt.Sprintf("screenframe:%d:%d", id, n) }

// Screen returns the stored state of a job's check, or nil when it has none.
func (e *Engine) Screen(id int64) *ScreenResult {
	var r ScreenResult
	if json.Unmarshal([]byte(e.St.KV(screenKey(id))), &r) != nil || r.Status == "" {
		return nil
	}
	return &r
}

// ScreenFrame returns the JPEG kept for finding n of a job.
func (e *Engine) ScreenFrame(id int64, n int) ([]byte, bool) {
	if n < 0 || n >= screenMaxFrames {
		return nil, false
	}
	b, err := base64.StdEncoding.DecodeString(e.St.KV(screenFrameKey(id, n)))
	return b, err == nil && len(b) > 0
}

func (e *Engine) saveScreen(id int64, r *ScreenResult) {
	b, _ := json.Marshal(r)
	e.St.SetKV(screenKey(id), string(b))
}

// clearScreen removes everything the check stored for a job that is finished, rejected or deleted.
func (e *Engine) clearScreen(id int64) {
	e.St.DeleteKV(screenGoneKey(id))
	e.St.DeleteKV(screenKey(id))
	e.St.DeleteKV(screenParkKey(id))
	e.St.DeleteKV(screenUnparkKey(id))
	e.clearFrames(id)
}

func (e *Engine) clearFrames(id int64) {
	for i := range screenMaxFrames {
		e.St.DeleteKV(screenFrameKey(id, i))
	}
}

// forgetScreen restarts an unapproved, finished check so that "Retry now" checks again. An error keeps the frames
// already judged.
func (e *Engine) forgetScreen(id int64) {
	defer e.jobMu.lock(id)()
	r := e.Screen(id)
	if r == nil || r.Approved || r.Status == "clean" || r.Status == "running" {
		return
	}
	if r.Status == "flagged" {
		r.Done, r.Findings = nil, []ScreenFinding{}
	}
	r.Status, r.Error, r.RetryAt = "running", "", 0
	e.saveScreen(id, r)
}

// ApproveScreen records that the user accepts what the check found (or that it could not run) and lets the job go on
// under the usual rules: dry run and manual approval still apply to the replacement itself. token must be the one
// served with the findings the user looked at.
func (e *Engine) ApproveScreen(ctx context.Context, id int64, token string) error {
	err := func() error {
		defer e.jobMu.lock(id)()
		j, err := e.St.Job(id)
		if err != nil {
			return err
		}
		r := e.Screen(id)
		if j.Status != "holding" || !r.pending() {
			return errors.New("this job is not waiting on the promo check")
		}
		if r.Status == "running" {
			return errors.New("the promo check is still running; look again when it has finished")
		}
		if token != r.Token() {
			return errors.New("the findings changed since you looked at them; review them again")
		}
		r.Approved = true
		e.saveScreen(id, r)
		if got := e.Screen(id); got == nil || !got.Approved {
			return errors.New("could not record the approval; try again")
		}
		e.St.Event("info", fmt.Sprintf("%s S%02d: promo check approved by hand", j.Title, j.Season))
		j.Message = "promo check approved; continuing"
		return e.St.UpdateJob(j)
	}()
	if err != nil {
		return err
	}
	if _, err := e.AdvanceJob(ctx, id); err != nil {
		e.RunNow() // the approval is recorded; the next cycle carries on
	}
	return nil
}

// screenGate turns an "ok" verdict into a hold while the check is enabled and has not passed: still running, with a
// finding, or failed. It never calls the model itself; that happens in a background worker.
func (e *Engine) screenGate(inst store.Instance, set store.Settings, j *store.Job, v verdict) verdict {
	if set.ScreenURL == "" || v.State != "ok" {
		return v
	}
	samples := screenSamples(v.Screen)
	model, pack := screenModelID(set), screenPackID(inst, samples)
	r := e.Screen(j.ID)
	// A result stands for the same pack; files that cannot be read right now say nothing about that. A changed server
	// or model only restarts a check that has not been passed or approved.
	switch {
	case r == nil || !slices.Equal(r.Samples, samples) || (pack != "" && r.Pack != "" && r.Pack != pack) || (r.pending() && r.Model != model):
		e.clearFrames(j.ID)
		sum := sha256.Sum256([]byte(model + pack + strings.Join(samples, "\x00")))
		r = &ScreenResult{Status: "running", Findings: []ScreenFinding{}, Fingerprint: hex.EncodeToString(sum[:]),
			Samples: samples, Title: j.Title, Model: model, Pack: pack}
		e.saveScreen(j.ID, r)
	case (pack != "" && r.Pack == "") || r.Model != model:
		if pack != "" {
			r.Pack = pack
		}
		r.Model = model
		e.saveScreen(j.ID, r)
	}
	if r.pending() {
		e.resumeScreen(inst, set, j.ID, r)
		v.State, v.Kind, v.Message, v.Screened = "hold", holdOther, r.message(), true // holdOther: never auto-rejected
	}
	return v
}

// resumeScreen (re)starts the worker of an unfinished check: a new one, one interrupted by a restart, or a failed one
// whose backoff has passed. The caller holds the job's lock.
func (e *Engine) resumeScreen(inst store.Instance, set store.Settings, id int64, r *ScreenResult) {
	if r.Approved {
		return
	}
	if r.Status == "error" && time.Now().Unix() >= r.RetryAt {
		r.Status, r.Error = "running", ""
		e.saveScreen(id, r)
	}
	if r.Status != "running" || e.draining.Load() {
		return
	}
	if _, busy := e.screenActive.LoadOrStore(id, true); busy {
		return
	}
	e.screenWG.Add(1)
	go e.screenWorker(inst, set, id, r.Fingerprint)
}

// screenWorker judges the remaining frames of one job. Model calls run without any job lock; the lock is taken to
// read and to save each step, and the worker stops as soon as the job or its check is no longer the one it started on.
func (e *Engine) screenWorker(inst store.Instance, set store.Settings, id int64, fp string) {
	defer e.screenWG.Done()
	defer e.RunNow()
	defer e.screenActive.Delete(id)
	select {
	case e.screenSlot <- struct{}{}: // one model server: one job at a time
		defer func() { <-e.screenSlot }()
	case <-e.screenCtx.Done():
		return
	}
	ctx, cancel := context.WithTimeout(e.screenCtx, screenJobTimeout)
	defer cancel()
	for {
		path, at, ok := e.nextFrame(id, fp)
		if !ok {
			return
		}
		var img []byte
		var answer string
		err := ctx.Err()
		if err == nil {
			if img, err = frameFn(ctx, inst, e.screenPath(ctx, id, path), at); err != nil {
				err = fmt.Errorf("could not read a frame of %s at %gs: %w", filepath.Base(path), at, err)
			} else if answer, err = classifyFrame(ctx, set, img); err != nil {
				err = fmt.Errorf("the vision model failed on %s at %gs: %w", filepath.Base(path), at, err)
			}
		}
		if e.screenCtx.Err() != nil { // shutting down says nothing about the pack
			return
		}
		if ctx.Err() != nil {
			err = fmt.Errorf("the check took longer than %s", screenJobTimeout)
		}
		if !e.saveFrame(id, fp, path, at, img, answer, err) {
			return
		}
	}
}

func frameID(path string, at float64) string { return fmt.Sprintf("%s|%g", path, at) }

// liveScreen returns the job and its check when a worker for fingerprint fp still has something to do. The caller
// holds the job's lock.
func (e *Engine) liveScreen(id int64, fp string) (store.Job, *ScreenResult) {
	j, err := e.St.Job(id)
	r := e.Screen(id)
	if err != nil || r == nil || r.Approved || r.Status != "running" || r.Fingerprint != fp {
		return j, nil
	}
	switch j.Status {
	case "done", "failed", "lost", "importing":
		return j, nil
	}
	return j, r
}

// nextFrame picks the next frame to judge, finishing the check when there is none.
func (e *Engine) nextFrame(id int64, fp string) (string, float64, bool) {
	defer e.jobMu.lock(id)()
	j, r := e.liveScreen(id, fp)
	if r == nil {
		return "", 0, false
	}
	if len(r.Samples) == 0 {
		e.finishScreen(j, r, errors.New("there is no file to sample"))
		return "", 0, false
	}
	for _, p := range r.Samples {
		for _, at := range screenTimes {
			if !r.Done[frameID(p, at)] {
				return p, at, true
			}
		}
	}
	e.finishScreen(j, r, nil)
	return "", 0, false
}

// saveFrame records one judged frame, or the failure that ends this attempt. It reports whether to carry on.
func (e *Engine) saveFrame(id int64, fp, path string, at float64, img []byte, answer string, err error) bool {
	defer e.jobMu.lock(id)()
	j, r := e.liveScreen(id, fp)
	if r == nil {
		return false
	}
	if err != nil {
		e.finishScreen(j, r, err)
		return false
	}
	if screenFlagged(answer, r.Title) {
		n := len(r.Findings)
		keep := n < screenMaxFrames
		if keep {
			e.St.SetKV(screenFrameKey(id, n), base64.StdEncoding.EncodeToString(img))
		}
		r.Findings = append(r.Findings, ScreenFinding{File: path, At: at, Answer: answer, Frame: keep})
	}
	if r.Done == nil {
		r.Done = map[string]bool{}
	}
	r.Done[frameID(path, at)] = true
	e.saveScreen(id, r)
	return true
}

// finishScreen ends an attempt. The caller holds the job's lock.
func (e *Engine) finishScreen(j store.Job, r *ScreenResult, err error) {
	switch {
	case err != nil:
		r.Status, r.Error = "error", err.Error()
		r.Attempts++
		r.RetryAt = time.Now().Add(min(screenRetryBase<<min(r.Attempts-1, 10), screenRetryMax)).Unix()
	case len(r.Findings) > 0:
		r.Status = "flagged"
	default:
		r.Status = "clean"
	}
	e.saveScreen(j.ID, r)
	if !r.pending() {
		return
	}
	e.St.Event("warn", fmt.Sprintf("%s S%02d: %s", j.Title, j.Season, r.message()))
	if j.Status == "holding" && strings.HasPrefix(j.Message, screenMessage) {
		msg := r.message()
		if _, note, found := strings.Cut(j.Message, screenNote); found {
			msg += screenNote + note
		}
		j.Message = msg
		_ = e.St.UpdateJob(j)
	}
}

// passiveKey marks an advance made while no cycle runs: it may move a check along, but it starts no replacement the
// user did not ask for and rejects nothing.
type passiveKey struct{}

func manualKey(id int64) string { return fmt.Sprintf("screenmanual:%d", id) }

// userStarted: the user approved the check, asked for this job to run (Adopt, Retry now), or it is from a one-off run.
func (e *Engine) userStarted(id int64) bool {
	r := e.Screen(id)
	return e.St.KV(manualKey(id)) != "" || (r != nil && r.Approved)
}

// advancePassed keeps the promo check's jobs moving while no cycle runs: it resumes pending checks and retries, and
// takes passed ones on to "ready" (or into the replacement, for jobs the user started).
func (e *Engine) advancePassed(ctx context.Context) {
	jobs, err := e.St.Jobs(true, 10000)
	if err != nil {
		return
	}
	byInst := map[int64][]store.Job{}
	for _, j := range jobs {
		parked := e.parking(j.ID) != nil
		if !parked && e.Screen(j.ID) == nil {
			continue
		}
		// An import that is under way must be followed (and retried): its old files may already be deleted.
		if j.Status != "importing" && j.Status != "holding" {
			continue
		}
		if j.Status == "importing" || parked || strings.HasPrefix(j.Message, "promo check") ||
			(strings.HasPrefix(j.Message, "waiting: ") && e.userStarted(j.ID)) {
			byInst[j.InstID] = append(byInst[j.InstID], j)
		}
	}
	for id, js := range byInst {
		if inst, err := e.St.Instance(id); err == nil && inst.Enabled {
			e.safeAdvance(ctx, inst, e.St.Settings(), js)
		}
	}
}

// safeAdvance is advancePassed for one instance, with the panic and health handling of a cycle.
func (e *Engine) safeAdvance(ctx context.Context, inst store.Instance, set store.Settings, jobs []store.Job) {
	defer func() {
		if p := recover(); p != nil {
			e.St.Event("error", fmt.Sprintf("%s: panic while advancing checked jobs: %v", inst.Name, p))
		}
	}()
	var c *sonarr.Client
	var queue []sonarr.QueueItem
	for _, j := range jobs {
		if e.draining.Load() {
			return
		}
		if set.ScreenURL != "" && e.parking(j.ID) == nil && e.resumePending(inst, set, j.ID) {
			e.retryPark(ctx, set, j.ID)
			continue // nothing to verify again until the check has an answer
		}
		if c == nil {
			c = client(inst)
			why := healthy(ctx, c)
			e.mu.Lock()
			e.Healthy[inst.ID] = why
			e.mu.Unlock()
			if why != "" {
				e.warnOften(fmt.Sprintf("screen-health:%d", inst.ID), fmt.Sprintf("%s unhealthy (%s); checked jobs wait", inst.Name, why))
				return
			}
			var err error
			if queue, err = c.Queue(ctx, time.Minute); err != nil {
				return
			}
		}
		e.advance(context.WithValue(ctx, passiveKey{}, true), inst, c, set, j, queue)
	}
}

// resumePending restarts the worker of an unfinished check, and reports whether the job has one.
func (e *Engine) resumePending(inst store.Instance, set store.Settings, id int64) bool {
	defer e.jobMu.lock(id)()
	r := e.Screen(id)
	if r == nil || !r.pending() {
		return false
	}
	e.resumeScreen(inst, set, id, r)
	return true
}

// retryPark tries again to move an unchecked pack out of Sonarr's category when the last attempt failed.
func (e *Engine) retryPark(ctx context.Context, set store.Settings, id int64) {
	defer e.jobMu.lock(id)()
	j, err := e.St.Job(id)
	r := e.Screen(id)
	if err != nil || r == nil || j.Status != "holding" || !strings.HasSuffix(j.Message, parkWarning) {
		return
	}
	if msg := r.message() + e.parkScreened(ctx, set, &j); msg != j.Message {
		j.Message = msg
		_ = e.St.UpdateJob(j)
	}
}

// stopScreens cancels running workers; their checks resume from the saved frames after a restart.
func (e *Engine) stopScreens() {
	if e.screenStop != nil {
		e.screenStop()
	}
}

// screenSamples picks one file per season and release group: the second when there are several.
func screenSamples(files []screenFile) []string {
	groups := map[string][]string{}
	for _, f := range files {
		k := fmt.Sprintf("%d|%s", f.Season, strings.ToLower(f.Group))
		groups[k] = append(groups[k], f.Path)
	}
	var out []string
	for _, paths := range groups {
		sort.Strings(paths)
		out = append(out, paths[min(1, len(paths)-1)])
	}
	sort.Strings(out)
	return out
}

func screenModelID(set store.Settings) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%q %q", set.ScreenURL, set.ScreenModel))
	return hex.EncodeToString(sum[:])
}

// screenPackID identifies the sampled files by name and size only: parking the torrent can move them, which must not
// look like a new pack. It is "" when any of them cannot be read, which says nothing about whether they changed.
func screenPackID(inst store.Instance, samples []string) string {
	var b []byte
	for _, p := range samples {
		st, err := os.Stat(filepath.Clean(mapPath(inst, p)))
		if err != nil {
			return ""
		}
		b = fmt.Appendf(b, "%q %d\n", p, st.Size())
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var (
	// Words that name a streaming service's or studio's own intro, or a recap.
	screenExempt = regexp.MustCompile(`(?i)\b(netflix|paramount|starz|showtime|mgm|crackle|warner|studios|previously|dc comics)\b`)
	// "original" and "presents" alone say too little to excuse a logo or a watermark, only a text card.
	screenExemptC = regexp.MustCompile(`(?i)\b(original|presents)\b`)
	screenYear    = regexp.MustCompile(`\s*\((19|20)\d\d\)$`)
)

func notWord(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }

// screenPick is the option letter an answer starts with. ok is false when it does not start with one, which means
// the model did not answer the question.
func screenPick(answer string) (pick byte, ok bool) {
	a := strings.TrimLeftFunc(answer, notWord)
	if a == "" || !strings.ContainsRune("ABCDabcd", rune(a[0])) {
		return 0, false
	}
	if next, n := utf8.DecodeRuneInString(a[1:]); n > 0 && !notWord(next) {
		return 0, false
	}
	return a[0] &^ 0x20, true
}

// screenFlagged reads a usable answer: A, B or C is a finding, unless the text names a streaming service's or
// studio's own intro, a recap, or the show itself.
func screenFlagged(answer, title string) bool {
	pick, ok := screenPick(answer)
	if !ok || pick == 'D' || screenExempt.MatchString(answer) || (pick == 'C' && screenExemptC.MatchString(answer)) {
		return false
	}
	// A one or two letter title would appear in almost any answer, so it exempts nothing.
	t := strings.TrimSpace(screenYear.ReplaceAllString(title, ""))
	return len(t) < 3 || !regexp.MustCompile(`(?i)(^|[^\pL\pN])`+regexp.QuoteMeta(t)+`($|[^\pL\pN])`).MatchString(answer)
}

// classifyFrame asks the model (an OpenAI-compatible chat completions endpoint) about one JPEG.
func classifyFrame(ctx context.Context, set store.Settings, img []byte) (string, error) {
	timeout := time.Duration(set.ScreenTimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = screenDefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body := map[string]any{
		"temperature": 0, "max_tokens": 20,
		"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": screenPrompt},
			map[string]any{"type": "image_url", "image_url": map[string]string{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(img)}},
		}}},
	}
	if set.ScreenModel != "" {
		body["model"] = set.ScreenModel
	}
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(set.ScreenURL, "/")+"/v1/chat/completions", bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := screenHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", errors.New("HTTP " + strconv.Itoa(res.StatusCode))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("unreadable answer: %w", err)
	}
	if len(out.Choices) == 0 || strings.TrimSpace(out.Choices[0].Message.Content) == "" {
		return "", errors.New("empty answer")
	}
	answer := []rune(strings.Join(strings.Fields(out.Choices[0].Message.Content), " "))
	text := string(answer[:min(len(answer), 300)])
	if _, ok := screenPick(text); !ok {
		return "", fmt.Errorf("unusable answer %q", string(answer[:min(len(answer), 80)]))
	}
	return text, nil
}

// screenHTTP never follows a redirect: the frames go only to the configured server.
var screenHTTP = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// frameFn is swappable so tests run without ffmpeg.
var frameFn = extractFrame

// extractFrame returns one 640x360 JPEG from a pack file, through the instance's path mapping.
func extractFrame(ctx context.Context, inst store.Instance, path string, at float64) ([]byte, error) {
	local := filepath.Clean(mapPath(inst, path))
	if !filepath.IsAbs(local) { // never let a name that starts with "-" be read as an ffmpeg option
		return nil, errors.New("not an absolute path")
	}
	if st, err := os.Stat(local); err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("the file is not readable here (mount the download directory and set the instance path fields)")
	}
	ctx, cancel := context.WithTimeout(ctx, screenFrameTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-protocol_whitelist", "file",
		"-format_whitelist", screenFormats, // real containers only: no playlist, concat or image-list demuxers
		"-ss", strconv.FormatFloat(at, 'f', -1, 64), "-i", local, "-map", "0:v:0", "-frames:v", "1",
		"-vf", "scale=640:360:out_range=full,format=yuvj420p", "-f", "image2pipe", "-c:v", "mjpeg", "pipe:1")
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(errOut.String())
		return nil, fmt.Errorf("ffmpeg: %w %s", err, msg[:min(len(msg), 200)])
	}
	if len(out) == 0 {
		return nil, errors.New("ffmpeg produced no frame (is the file shorter than that?)")
	}
	return out, nil
}
