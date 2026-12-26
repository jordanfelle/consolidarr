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
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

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
)

var screenTimes = []float64{1.5, 5, 10, 15}

// ScreenFinding is one flagged frame.
type ScreenFinding struct {
	File   string  `json:"file"`
	At     float64 `json:"at"` // seconds from the start
	Answer string  `json:"answer"`
	Frame  bool    `json:"frame"` // the frame image was kept
}

// ScreenResult is the stored outcome of a job's check.
type ScreenResult struct {
	Status      string          `json:"status"` // clean, flagged or error
	Approved    bool            `json:"approved"`
	Error       string          `json:"error,omitempty"`
	Findings    []ScreenFinding `json:"findings"`
	Fingerprint string          `json:"fingerprint,omitempty"` // of the model settings and the sampled files
}

func (r *ScreenResult) pending() bool { return r != nil && !r.Approved && r.Status != "clean" }

func (r *ScreenResult) message() string {
	const next = ". Nothing was imported or deleted. Check it, then approve to continue or reject the pack"
	if r.Status == "error" {
		return screenMessage + "could not be completed (" + r.Error + ")" + next + "; Retry now runs the check again"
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

// Screen returns the stored result of a job's check, or nil when it has none.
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

// forgetScreen drops an unapproved result so that "Retry now" checks again.
func (e *Engine) forgetScreen(id int64) {
	defer e.jobMu.lock(id)()
	if r := e.Screen(id); r != nil && !r.Approved {
		e.St.SetKV(screenKey(id), "")
	}
}

// ApproveScreen records that the user accepts what the check found (or that it could not run) and lets the job go on
// under the usual rules: dry run and manual approval still apply to the replacement itself.
func (e *Engine) ApproveScreen(ctx context.Context, id int64) error {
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

// screenGate turns an "ok" verdict into a hold when the check is enabled and has a finding, or could not be made, that
// the user has not approved.
func (e *Engine) screenGate(ctx context.Context, inst store.Instance, set store.Settings, j *store.Job, v verdict) verdict {
	if set.ScreenURL == "" || v.State != "ok" {
		return v
	}
	samples := screenSamples(v.Screen)
	fp := screenFingerprint(inst, set, samples)
	r := e.Screen(j.ID)
	if r == nil || r.Fingerprint != fp {
		var frames [][]byte
		r, frames = runScreen(ctx, inst, set, j.Title, samples)
		if ctx.Err() != nil { // shutting down or the request was cancelled: that says nothing about the pack
			v.State, v.Message = "retry", ""
			return v
		}
		r.Fingerprint = fp
		for i := 0; i < screenMaxFrames; i++ {
			img := ""
			if i < len(frames) {
				img = base64.StdEncoding.EncodeToString(frames[i])
			}
			if img != "" || e.St.KV(screenFrameKey(j.ID, i)) != "" {
				e.St.SetKV(screenFrameKey(j.ID, i), img)
			}
		}
		e.saveScreen(j.ID, r)
		if r.pending() {
			e.St.Event("warn", fmt.Sprintf("%s S%02d: %s", j.Title, j.Season, r.message()))
		}
	}
	if r.pending() {
		v.State, v.Kind, v.Message = "hold", holdOther, r.message() // holdOther: never auto-rejected
	}
	return v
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

func screenFingerprint(inst store.Instance, set store.Settings, samples []string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q\n", set.ScreenURL, set.ScreenModel)
	for _, p := range samples {
		var size, mod int64
		if st, err := os.Stat(filepath.Clean(mapPath(inst, p))); err == nil {
			size, mod = st.Size(), st.ModTime().UnixNano()
		}
		fmt.Fprintf(h, "%q %d %d\n", p, size, mod)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// runScreen checks every sample. The first failure ends it with an "error" result. frames[i] belongs to Findings[i].
func runScreen(ctx context.Context, inst store.Instance, set store.Settings, title string, samples []string) (*ScreenResult, [][]byte) {
	r := &ScreenResult{Status: "clean", Findings: []ScreenFinding{}}
	var frames [][]byte
	fail := func(format string, a ...any) (*ScreenResult, [][]byte) {
		r.Status, r.Error = "error", fmt.Sprintf(format, a...)
		return r, frames
	}
	if len(samples) == 0 {
		return fail("there is no file to sample")
	}
	for _, p := range samples {
		for _, at := range screenTimes {
			img, err := frameFn(ctx, inst, p, at)
			if err != nil {
				return fail("could not read a frame of %s at %gs: %v", filepath.Base(p), at, err)
			}
			answer, err := classifyFrame(ctx, set, img)
			if err != nil {
				return fail("the vision model failed on %s at %gs: %v", filepath.Base(p), at, err)
			}
			if !screenFlagged(answer, title) {
				continue
			}
			keep := len(frames) < screenMaxFrames
			if keep {
				frames = append(frames, img)
			}
			r.Status = "flagged"
			r.Findings = append(r.Findings, ScreenFinding{File: p, At: at, Answer: answer, Frame: keep})
		}
	}
	return r, frames
}

var (
	screenExempt = regexp.MustCompile(`(?i)original|netflix|paramount|starz|showtime|mgm|crackle|warner|studios|previously|presents|dc comics`)
	screenYear   = regexp.MustCompile(`\s*\((19|20)\d\d\)$`)
)

// screenFlagged reads the model's answer: A, B or C is a finding, unless the text names a streaming service's or
// studio's own intro, a recap, or the show itself.
func screenFlagged(answer, title string) bool {
	a := strings.TrimLeftFunc(answer, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
	if a == "" || !strings.ContainsRune("ABC", rune(a[0])) || screenExempt.MatchString(answer) {
		return false
	}
	// A one or two letter title would appear in almost any answer, so it exempts nothing.
	t := strings.ToLower(strings.TrimSpace(screenYear.ReplaceAllString(title, "")))
	return len(t) < 3 || !strings.Contains(strings.ToLower(answer), t)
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
	return string(answer[:min(len(answer), 300)]), nil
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
