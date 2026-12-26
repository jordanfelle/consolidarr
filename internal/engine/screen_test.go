package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jordanfelle/consolidarr/internal/sonarr"
	"github.com/jordanfelle/consolidarr/internal/store"
)

type fakeVision struct {
	*httptest.Server
	mu     sync.Mutex
	answer string
	status int
	calls  []map[string]any
}

func (f *fakeVision) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
func (f *fakeVision) set(status int, answer string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.answer = status, answer
}

func newFakeVision(t *testing.T, answer string) *fakeVision {
	t.Helper()
	f := &fakeVision{answer: answer, status: 200}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var body map[string]any
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(404)
			return
		}
		f.calls = append(f.calls, body)
		w.WriteHeader(f.status)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": f.answer}}}})
	}))
	t.Cleanup(f.Close)
	return f
}

func fakeFrames(t *testing.T, err error) {
	t.Helper()
	old := frameFn
	frameFn = func(context.Context, store.Instance, string, float64) ([]byte, error) { return []byte("jpeg"), err }
	t.Cleanup(func() { frameFn = old })
}

func screened(f *fakeVision) store.Settings {
	s := live()
	s.ScreenURL, s.ScreenModel = f.URL+"/", "vision"
	return s
}

// check runs one pass of the job, waits for the background worker, and runs the pass that sees its result.
func check(v *env, t *testing.T, id int64, set store.Settings) store.Job {
	t.Helper()
	_ = v.st.SaveSettings(set)
	for range 2 {
		v.e.advance(context.Background(), v.inst, v.c, set, v.status(t, id), completed())
		v.e.screenWG.Wait()
	}
	return v.status(t, id)
}

func pass(v *env, t *testing.T, id int64, set store.Settings, queue []sonarr.QueueItem) store.Job {
	t.Helper()
	v.e.advance(context.Background(), v.inst, v.c, set, v.status(t, id), queue)
	return v.status(t, id)
}

func token(v *env, id int64) string { return v.e.Screen(id).Token() }

func TestScreenDisabled(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	fakeFrames(t, errors.New("must not be called"))
	j := v.job(t, time.Time{})
	v.e.advance(context.Background(), v.inst, v.c, live(), j, completed())
	if got := v.status(t, j.ID); got.Status != "importing" || v.e.Screen(j.ID) != nil {
		t.Fatalf("status %q (%s), screen %v", got.Status, got.Message, v.e.Screen(j.ID))
	}
}

func TestScreenClean(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "D, an ordinary scene")
	fakeFrames(t, nil)
	j := v.job(t, time.Time{})
	if got := check(v, t, j.ID, screened(f)); got.Status != "importing" {
		t.Fatalf("status %q (%s)", got.Status, got.Message)
	}
	if f.count() != len(screenTimes) {
		t.Fatalf("%d model calls, want one per frame of one file", f.count())
	}
	req := f.calls[0]
	content := req["messages"].([]any)[0].(map[string]any)["content"].([]any)
	img := content[1].(map[string]any)["image_url"].(map[string]any)["url"]
	if req["model"] != "vision" || req["temperature"] != 0.0 || req["max_tokens"] != 20.0 || content[0].(map[string]any)["text"] != screenPrompt ||
		img != "data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString([]byte("jpeg")) {
		t.Fatalf("unexpected request %v", req)
	}
}

func TestScreenFlaggedHoldsUntilApproved(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "A, the MTV logo")
	fakeFrames(t, nil)
	_, _ = v.st.SaveInstance(storeInstance(v))
	_ = v.st.SaveSettings(screened(f))
	j := v.job(t, time.Time{})
	check(v, t, j.ID, screened(f))
	got := pass(v, t, j.ID, screened(f), completed())
	if got.Status != "holding" || !strings.HasPrefix(got.Message, screenMessage) || !strings.Contains(got.Message, "MTV") {
		t.Fatalf("status %q (%s)", got.Status, got.Message)
	}
	if len(v.fake.deleted) != 0 || len(v.fake.removed) != 0 || len(v.fake.mappedImports) != 0 {
		t.Fatalf("touched a flagged pack: deleted %v removed %v", v.fake.deleted, v.fake.removed)
	}
	if f.count() != len(screenTimes) {
		t.Fatalf("%d model calls: the result was not reused", f.count())
	}
	res := v.e.Screen(j.ID)
	if img, ok := v.e.ScreenFrame(j.ID, 0); !ok || string(img) != "jpeg" || len(res.Findings) != 4 || res.Findings[0].At != 1.5 {
		t.Fatalf("findings %+v", res)
	}
	// A restart keeps the hold: a new engine on the same store does not ask the model again.
	restarted := New(v.st)
	restarted.advance(context.Background(), v.inst, v.c, screened(f), v.status(t, j.ID), completed())
	if got := v.status(t, j.ID); got.Status != "holding" || f.count() != len(screenTimes) {
		t.Fatalf("after restart: %q, %d calls", got.Status, f.count())
	}
	if err := v.e.ApproveScreen(context.Background(), j.ID, "stale"); err == nil || v.e.Screen(j.ID).Approved {
		t.Fatal("approved findings that were not the ones shown")
	}
	shown := token(v, j.ID)
	if err := v.e.ApproveScreen(context.Background(), j.ID, shown); err != nil {
		t.Fatal(err)
	}
	if got := pass(v, t, j.ID, screened(f), completed()); got.Status != "importing" || !v.e.Screen(j.ID).Approved {
		t.Fatalf("after approval: %q (%s)", got.Status, got.Message)
	}
	if err := v.e.ApproveScreen(context.Background(), j.ID, shown); err == nil {
		t.Fatal("approved twice")
	}
}

func TestScreenFailsClosed(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		answer string
		frame  error
	}{
		"model error": {status: 500, answer: "D"},
		"empty":       {status: 200},
		"no frame":    {status: 200, answer: "D", frame: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			v := setup(t, []int{1, 2, 3})
			f := newFakeVision(t, c.answer)
			f.set(c.status, c.answer)
			fakeFrames(t, c.frame)
			set := screened(f)
			set.AllowUnverified = true
			j := v.job(t, time.Time{})
			got := check(v, t, j.ID, set)
			if got.Status != "holding" || !strings.Contains(got.Message, "could not be completed") || len(v.fake.deleted) != 0 {
				t.Fatalf("status %q (%s), deleted %v", got.Status, got.Message, v.fake.deleted)
			}
			// "Retry now" drops the failed result; an unapproved one is never silently kept or passed.
			v.e.forgetScreen(j.ID)
			fakeFrames(t, nil)
			f.set(200, "D")
			if got := check(v, t, j.ID, set); got.Status != "importing" {
				t.Fatalf("after retry: %q (%s)", got.Status, got.Message)
			}
		})
	}
}

func TestScreenGatesReviewApproval(t *testing.T) {
	v, _, j := approveEnv(t, "Show.S03E01.mkv", "Show.S03E02.mkv", "Show.S03E03.mkv")
	f := newFakeVision(t, "C, watch next week")
	fakeFrames(t, nil)
	_ = v.st.SaveSettings(screened(f))
	tok := tokenOf(t, v, j)
	err := v.e.ApproveReview(context.Background(), v.liveInst(), j, tok)
	if err == nil || !strings.HasPrefix(err.Error(), screenMessage) || len(v.fake.mappedImports) != 0 || len(v.fake.deleted) != 0 {
		t.Fatalf("err %v, imports %v", err, v.fake.mappedImports)
	}
	if got := v.status(t, j.ID); got.Status != "holding" || !strings.HasPrefix(got.Message, screenMessage) {
		t.Fatalf("status %q (%s)", got.Status, got.Message)
	}
	v.e.screenWG.Wait()
	if err := v.e.ApproveScreen(context.Background(), j.ID, token(v, j.ID)); err != nil {
		t.Fatal(err)
	}
	cur := v.status(t, j.ID)
	if err := v.e.ApproveReview(context.Background(), v.liveInst(), cur, tokenOf(t, v, cur)); err != nil || len(v.fake.mappedImports) != 1 {
		t.Fatalf("err %v, imports %v", err, v.fake.mappedImports)
	}
}

func TestScreenFilter(t *testing.T) {
	for answer, want := range map[string]bool{
		"A, the HISTORY logo":       true,
		"**B** - a small logo":      true,
		"(C) Tonight at 9":          true,
		"C a poster":                true,
		"D, a show title":           false,
		"The frame shows nothing":   false,
		"":                          false,
		"A, the Netflix logo":       false,
		"A: Warner Bros":            false,
		"C, PREVIOUSLY on":          false,
		"B, DC Comics":              false,
		"A, the Some Show logo":     false,
		"B, an ORIGINAL series box": true,
		"A, Paramount mountain":     false,
		"a. MTV logo":               true,
		"A, a warnerish logo":       true,
		"A, original":               true,
		"B, FOX presents":           true,
		"C, an ORIGINAL series":     false,
		"C, HBO presents":           false,
		"C, Netflix":                false,
		"D, MTV logo":               false,
	} {
		if got := screenFlagged(answer, "Some Show (2019)"); got != want {
			t.Errorf("%q: flagged %v, want %v", answer, got, want)
		}
	}
	if !screenFlagged("A, the USA logo", "Us") {
		t.Error("a two letter title must not exempt anything")
	}
}

func TestScreenSamples(t *testing.T) {
	got := screenSamples([]screenFile{
		{"/p/s1e3", 1, "AAA"}, {"/p/s1e1", 1, "aaa"}, {"/p/s1e2", 1, "AAA"},
		{"/p/s1e4", 1, "BBB"}, {"/p/s2e1", 2, "AAA"}, {"/p/s2e2", 2, "AAA"},
	})
	if want := []string{"/p/s1e2", "/p/s1e4", "/p/s2e2"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestScreenUnusableAnswerHolds(t *testing.T) {
	for _, answer := range []string{"I'm sorry, I cannot tell", "The best answer is A", "1", "Cannot say"} {
		t.Run(answer, func(t *testing.T) {
			v := setup(t, []int{1, 2, 3})
			f := newFakeVision(t, answer)
			fakeFrames(t, nil)
			j := v.job(t, time.Time{})
			got := check(v, t, j.ID, screened(f))
			if got.Status != "holding" || v.e.Screen(j.ID).Status != "error" || len(v.fake.deleted) != 0 {
				t.Fatalf("status %q (%s)", got.Status, got.Message)
			}
		})
	}
}

func TestScreenUsesSettingsAndTimestampFromAfterTheCheck(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "D")
	fakeFrames(t, nil)
	set := screened(f)
	_ = v.st.SaveSettings(set)
	j := v.job(t, time.Time{})
	pass(v, t, j.ID, set, completed())
	v.e.screenWG.Wait()
	dry := set
	dry.DryRun = true
	_ = v.st.SaveSettings(dry) // turned on while the frames were being judged; the caller still holds the old settings
	if got := pass(v, t, j.ID, set, completed()); got.Status != "ready" || len(v.fake.deleted) != 0 {
		t.Fatalf("status %q (%s), deleted %v", got.Status, got.Message, v.fake.deleted)
	}
	old := time.Now().Add(-time.Hour)
	if got := v.e.screenGate(v.inst, set, &j, verdict{State: "ok", At: old}); !got.At.Equal(old) {
		t.Fatal("the check reset the verification time, which skips the re-verify before deleting")
	}
	v.e.screenWG.Wait()
}

// parkedEnv is a job whose torrent sits in Sonarr's "btn" category, with qBittorrent access.
func parkedEnv(t *testing.T, answer string) (*env, *fakeQbit, *fakeVision, store.Job, store.Settings) {
	t.Helper()
	v := setup(t, []int{1, 2, 3})
	q := newFakeQbit(t, "btn", 1)
	v.e.Qbit = q.client()
	f := newFakeVision(t, answer)
	set := screened(f)
	_ = v.st.SaveSettings(set)
	_, _ = v.st.SaveInstance(storeInstance(v))
	j := v.job(t, time.Now().Add(-2*time.Hour))
	j.DownloadID = "d"
	if err := v.st.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	return v, q, f, j, set
}

func (f *fakeQbit) category() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, _ := f.torrent["category"].(string)
	return c
}

func TestScreenParksUntilPassed(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "D")
	var mu sync.Mutex
	var read []string
	old := frameFn
	frameFn = func(_ context.Context, _ store.Instance, p string, _ float64) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		read = append(read, p)
		return []byte("jpeg"), nil
	}
	t.Cleanup(func() { frameFn = old })
	v.e.screenSlot <- struct{}{} // hold the worker back until the files have "moved"
	got := pass(v, t, j.ID, set, completed())
	if q.category() != DefaultReviewCategory || got.Status != "holding" || !strings.Contains(got.Message, "leaves it alone") {
		t.Fatalf("category %q, %q (%s)", q.category(), got.Status, got.Message)
	}
	q.mu.Lock()
	q.torrent["content_path"] = "/moved/pack"
	q.mu.Unlock()
	<-v.e.screenSlot
	v.e.screenWG.Wait()
	if len(read) == 0 || !strings.HasPrefix(read[0], "/moved/pack/") {
		t.Fatalf("frames were read from %v, not from where the torrent is", read)
	}
	// Parked, it is not in Sonarr's queue; that must not write the job off.
	if got = pass(v, t, j.ID, set, nil); q.category() != "btn" || got.Status != "holding" {
		t.Fatalf("after a clean check: category %q, %q (%s)", q.category(), got.Status, got.Message)
	}
	if got = pass(v, t, j.ID, set, nil); got.Status != "holding" {
		t.Fatalf("waiting for Sonarr: %q (%s)", got.Status, got.Message)
	}
	q.mu.Lock()
	q.torrent["content_path"] = "/dl/pack"
	q.mu.Unlock()
	if got = pass(v, t, j.ID, set, completed()); got.Status != "importing" {
		t.Fatalf("%q (%s)", got.Status, got.Message)
	}
}

func TestScreenRejectAndDeleteOfParkedPack(t *testing.T) {
	for _, action := range []string{"reject", "delete"} {
		t.Run(action, func(t *testing.T) {
			v, q, _, j, set := parkedEnv(t, "A, the MTV logo")
			fakeFrames(t, nil)
			v.fake.history = []map[string]any{{"id": 7, "eventType": "grabbed", "downloadId": "D"}}
			check(v, t, j.ID, set)
			if q.category() != DefaultReviewCategory {
				t.Fatalf("category %q", q.category())
			}
			if action == "reject" {
				got, err := v.e.RejectJob(context.Background(), j.ID, true)
				// marking the grab failed makes Sonarr search, so no second search may be started
				if err != nil || got.Status != "failed" || v.fake.failed.Load() != 7 || len(v.fake.searches) != 0 {
					t.Fatalf("%v %q (%s), blocklisted %d, searches %v", err, got.Status, got.Message, v.fake.failed.Load(), v.fake.searches)
				}
			} else if err := v.e.DeleteJob(context.Background(), j.ID, true); err != nil {
				t.Fatal(err)
			}
			if q.category() != "seed-btn" || len(v.fake.deleted) != 0 {
				t.Fatalf("category %q, deleted %v", q.category(), v.fake.deleted)
			}
			for _, k := range []string{screenKey(j.ID), screenFrameKey(j.ID, 0), screenParkKey(j.ID)} {
				if v.st.KV(k) != "" {
					t.Errorf("%s was left behind", k)
				}
			}
		})
	}
}

func TestScreenWarnsWhenItCannotPark(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "A, a logo")
	fakeFrames(t, nil)
	j := v.job(t, time.Time{})
	if got := check(v, t, j.ID, screened(f)); !strings.Contains(got.Message, "may import it by itself") {
		t.Fatalf("message %q", got.Message)
	}
}

func TestScreenStateIsDroppedWhenDone(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "D")
	fakeFrames(t, nil)
	j := v.job(t, time.Time{})
	got := check(v, t, j.ID, screened(f))
	if err := v.e.markImportedBySonarr(context.Background(), v.inst, &got, 3); err != nil || v.st.KV(screenKey(j.ID)) != "" {
		t.Fatalf("err %v, kept %q", err, v.st.KV(screenKey(j.ID)))
	}
}

// slowVision answers only when released, so a test can act while a model call is in flight.
func slowVision(t *testing.T) (url string, called, release chan struct{}) {
	t.Helper()
	called, release = make(chan struct{}, 16), make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		called <- struct{}{}
		select {
		case <-release:
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"D"}}]}`))
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(s.Close)
	return s.URL, called, release
}

func TestScreenDoesNotBlockPassesOrReject(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	url, called, release := slowVision(t)
	fakeFrames(t, nil)
	set := live()
	set.ScreenURL = url
	_ = v.st.SaveSettings(set)
	_, _ = v.st.SaveInstance(storeInstance(v))
	j := v.job(t, time.Time{})
	if got := pass(v, t, j.ID, set, completed()); got.Status != "holding" || !strings.Contains(got.Message, "still running") {
		t.Fatalf("%q (%s)", got.Status, got.Message)
	}
	<-called
	if err := v.e.ApproveScreen(context.Background(), j.ID, token(v, j.ID)); err == nil {
		t.Fatal("approved a check that has not finished")
	}
	done := make(chan error, 1)
	go func() {
		_, err := v.e.RejectJob(context.Background(), j.ID, false)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reject waited for the model")
	}
	close(release)
	v.e.screenWG.Wait()
	if got := v.status(t, j.ID); got.Status != "failed" || v.e.Screen(j.ID) != nil || len(v.fake.deleted) != 0 {
		t.Fatalf("%q (%s), screen %v", got.Status, got.Message, v.e.Screen(j.ID))
	}
}

func TestScreenTimeCapAndRestart(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	url, called, release := slowVision(t)
	fakeFrames(t, nil)
	set := live()
	set.ScreenURL = url
	_ = v.st.SaveSettings(set)
	j := v.job(t, time.Time{})

	// A shutdown mid-check records no failure, and a new engine carries it on.
	pass(v, t, j.ID, set, completed())
	<-called
	v.e.Drain()
	v.e.screenWG.Wait()
	if r := v.e.Screen(j.ID); r.Status != "running" {
		t.Fatalf("after shutdown: %+v", r)
	}
	old := screenJobTimeout
	screenJobTimeout = 200 * time.Millisecond
	t.Cleanup(func() { screenJobTimeout = old })
	v.e = New(v.st)
	pass(v, t, j.ID, set, completed())
	v.e.screenWG.Wait()
	if r := v.e.Screen(j.ID); r.Status != "error" || !strings.Contains(r.Error, "took longer") {
		t.Fatalf("after the cap: %+v", r)
	}
	close(release)
}

func TestScreenRetriesErrorsWithBackoffAndKeepsProgress(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "D")
	var n atomic.Int32
	var broken atomic.Bool
	broken.Store(true)
	old, base := frameFn, screenRetryBase
	frameFn = func(context.Context, store.Instance, string, float64) ([]byte, error) {
		if n.Add(1) == 3 && broken.Load() {
			return nil, errors.New("boom")
		}
		return []byte("jpeg"), nil
	}
	t.Cleanup(func() { frameFn, screenRetryBase = old, base })
	screenRetryBase = time.Hour
	set := screened(f)
	j := v.job(t, time.Time{})
	check(v, t, j.ID, set)
	check(v, t, j.ID, set)
	if r := v.e.Screen(j.ID); r.Status != "error" || len(r.Done) != 2 || n.Load() != 3 {
		t.Fatalf("retried before the backoff passed, or lost progress: %+v after %d frames", r, n.Load())
	}
	broken.Store(false)
	r := v.e.Screen(j.ID)
	r.RetryAt = time.Now().Unix() - 1
	v.e.saveScreen(j.ID, r)
	if got := check(v, t, j.ID, set); got.Status != "importing" || f.count() != len(screenTimes) {
		t.Fatalf("%q (%s), %d model calls", got.Status, got.Message, f.count())
	}
}

func TestScreenPlainRejectOfParkedPackStartsNoSearch(t *testing.T) {
	v, _, _, j, set := parkedEnv(t, "A, the MTV logo")
	fakeFrames(t, nil)
	v.fake.history = []map[string]any{{"id": 7, "eventType": "grabbed", "downloadId": "D"}}
	check(v, t, j.ID, set)
	got, err := v.e.RejectJob(context.Background(), j.ID, false)
	if err != nil || got.Status != "failed" || v.fake.failed.Load() != 0 || len(v.fake.searches) != 0 {
		t.Fatalf("%v %q (%s), marked failed %d, searches %v", err, got.Status, got.Message, v.fake.failed.Load(), v.fake.searches)
	}
	if !strings.Contains(got.Message, "NOT blocklisted") || strings.Contains(got.Message, "and blocklisted") {
		t.Fatalf("message %q", got.Message)
	}
}

func TestScreenParkWithALostReplyIsStillKnown(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	q.lostReply = true
	got := check(v, t, j.ID, set)
	if p := v.e.parking(j.ID); p == nil || p.From != "btn" || p.To != DefaultReviewCategory || !strings.Contains(got.Message, "leaves it alone") {
		t.Fatalf("record %+v, message %q", p, got.Message)
	}
}

func TestScreenParkThatFailsSaysSoAndIsRetried(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	q.parkFails = true
	for range 2 {
		if got := check(v, t, j.ID, set); !strings.Contains(got.Message, "may import it by itself") || q.category() != "btn" {
			t.Fatalf("category %q, message %q", q.category(), got.Message)
		}
	}
	q.mu.Lock()
	q.parkFails = false
	q.mu.Unlock()
	if got := check(v, t, j.ID, set); q.category() != DefaultReviewCategory || !strings.Contains(got.Message, "leaves it alone") {
		t.Fatalf("category %q, message %q", q.category(), got.Message)
	}
}

func TestScreenReturnsATorrentAfterTheCategorySettingChanged(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	check(v, t, j.ID, set)
	set.ReviewCategory = "elsewhere"
	_ = v.st.SaveSettings(set)
	if err := v.e.ApproveScreen(context.Background(), j.ID, token(v, j.ID)); err != nil {
		t.Fatal(err)
	}
	pass(v, t, j.ID, set, nil)
	if q.category() != "btn" {
		t.Fatalf("stranded in %q", q.category())
	}
}

func TestScreenApprovalSurvivesAModelChange(t *testing.T) {
	v, q, f, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	check(v, t, j.ID, set)
	if err := v.e.ApproveScreen(context.Background(), j.ID, token(v, j.ID)); err != nil {
		t.Fatal(err)
	}
	pass(v, t, j.ID, set, nil) // moved back
	calls := f.count()
	set.ScreenModel = "another"
	got := check(v, t, j.ID, set)
	if got.Status != "importing" || !v.e.Screen(j.ID).Approved || f.count() != calls || q.category() != "btn" {
		t.Fatalf("%q (%s), approved %v, category %q", got.Status, got.Message, v.e.Screen(j.ID).Approved, q.category())
	}
}

func TestScreenUnreadableFileIsNotANewPack(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "A, a logo")
	fakeFrames(t, nil)
	p := filepath.Join(t.TempDir(), "e2.mkv")
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := screened(f)
	_ = v.st.SaveSettings(set)
	j := v.job(t, time.Time{})
	vd := verdict{State: "ok", Screen: []screenFile{{Path: p}}}
	v.e.screenGate(v.inst, set, &j, vd)
	v.e.screenWG.Wait()
	before := v.e.Screen(j.ID)
	before.Approved = true
	v.e.saveScreen(j.ID, before)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	if got := v.e.screenGate(v.inst, set, &j, vd); got.State != "ok" || v.e.Screen(j.ID).Fingerprint != before.Fingerprint {
		t.Fatalf("state %q, result %+v", got.State, v.e.Screen(j.ID))
	}
}

func TestDeletingAnInstanceCleansUpParkedJobs(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	check(v, t, j.ID, set)
	if err := v.e.DeleteInstance(context.Background(), j.InstID); err != nil {
		t.Fatal(err)
	}
	if q.category() != "seed-btn" {
		t.Fatalf("category %q", q.category())
	}
	for _, k := range []string{screenKey(j.ID), screenFrameKey(j.ID, 0), screenParkKey(j.ID), reviewCatKey(j.ID)} {
		if v.st.KV(k) != "" {
			t.Errorf("%s was left behind", k)
		}
	}
}

func TestDeletingAJobForgetsWhereItsTorrentCameFrom(t *testing.T) {
	v, _, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	check(v, t, j.ID, set)
	if err := v.e.DeleteJob(context.Background(), j.ID, true); err != nil {
		t.Fatal(err)
	}
	if v.st.KV(reviewCatKey(j.ID)) != "" {
		t.Fatal("the next job with this id would inherit the category")
	}
}

func TestScreenClosesAJobWhoseParkedTorrentIsGone(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	check(v, t, j.ID, set)
	old := screenGoneAfter
	screenGoneAfter = 0
	t.Cleanup(func() { screenGoneAfter = old })
	q.mu.Lock()
	q.torrent = nil
	q.mu.Unlock()
	for n := 1; n <= screenGoneTimes; n++ {
		got := pass(v, t, j.ID, set, nil)
		if want := n == screenGoneTimes; (got.Status == "lost") != want {
			t.Fatalf("pass %d: %q (%s)", n, got.Status, got.Message)
		}
	}
	if v.st.KV(screenKey(j.ID)) != "" || v.st.KV(screenParkKey(j.ID)) != "" {
		t.Fatal("state left behind")
	}
}

func TestScreenPassedJobMovesOnWithTheSchedulerOff(t *testing.T) {
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, "D")
	fakeFrames(t, nil)
	set := screened(f)
	set.SchedulerEnabled = false
	_ = v.st.SaveSettings(set)
	id, err := v.st.SaveInstance(storeInstance(v))
	if err != nil {
		t.Fatal(err)
	}
	j := v.job(t, time.Time{})
	j.InstID = id
	if err := v.st.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	v.fake.queueItems = []map[string]any{}
	for _, q := range completed() {
		b, _ := json.Marshal(q)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		v.fake.queueItems = append(v.fake.queueItems, m)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { v.e.Start(ctx); close(stopped) }()
	t.Cleanup(func() { cancel(); <-stopped; v.e.screenWG.Wait() })
	pass(v, t, j.ID, set, completed())
	for deadline := time.Now().Add(10 * time.Second); v.status(t, j.ID).Status != "ready"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			got := v.status(t, j.ID)
			t.Fatalf("still %q (%s)", got.Status, got.Message)
		}
	}
}

// offEnv holds a job on a finished or unfinished check with the scheduler off, its download listed and complete.
func offEnv(t *testing.T, answer string) (*env, *fakeVision, store.Job, store.Settings) {
	t.Helper()
	v := setup(t, []int{1, 2, 3})
	f := newFakeVision(t, answer)
	set := screened(f)
	set.SchedulerEnabled = false
	_ = v.st.SaveSettings(set)
	id, err := v.st.SaveInstance(storeInstance(v))
	if err != nil {
		t.Fatal(err)
	}
	j := v.job(t, time.Time{})
	j.InstID = id
	if err := v.st.UpdateJob(j); err != nil {
		t.Fatal(err)
	}
	v.fake.queueItems = nil
	for _, q := range completed() {
		b, _ := json.Marshal(q)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		v.fake.queueItems = append(v.fake.queueItems, m)
	}
	t.Cleanup(v.e.screenWG.Wait)
	return v, f, j, set
}

func idlePass(v *env) {
	v.e.advancePassed(context.Background())
	v.e.screenWG.Wait()
}

func TestSchedulerOffPassedCheckStopsAtReadyUnlessTheUserStartedIt(t *testing.T) {
	for name, start := range map[string]func(*env, int64){
		"":       func(*env, int64) {},
		"manual": func(v *env, id int64) { v.st.SetKV(manualKey(id), "1") },
		"approved": func(v *env, id int64) {
			r := v.e.Screen(id)
			r.Approved = true
			v.e.saveScreen(id, r)
		},
	} {
		t.Run("start="+name, func(t *testing.T) {
			fakeFrames(t, nil)
			v, _, j, set := offEnv(t, "D")
			pass(v, t, j.ID, set, completed())
			v.e.screenWG.Wait()
			start(v, j.ID)
			idlePass(v)
			want := "importing"
			if name == "" {
				want = "ready"
			}
			if got := v.status(t, j.ID); got.Status != want || (name == "" && len(v.fake.deleted) != 0) {
				t.Fatalf("%q (%s), want %q", got.Status, got.Message, want)
			}
		})
	}
}

func TestSchedulerOffResumesInterruptedAndFailedChecks(t *testing.T) {
	for _, status := range []string{"running", "error"} {
		t.Run(status, func(t *testing.T) {
			fakeFrames(t, nil)
			v, f, j, set := offEnv(t, "D")
			pass(v, t, j.ID, set, completed())
			v.e.screenWG.Wait()
			// as left by a restart, or by a failure whose backoff has passed
			r := v.e.Screen(j.ID)
			r.Status, r.Done, r.RetryAt = status, nil, 0
			v.e.saveScreen(j.ID, r)
			calls := f.count()
			idlePass(v)
			if f.count() == calls || v.e.Screen(j.ID).Status != "clean" {
				t.Fatalf("calls %d, result %+v", f.count()-calls, v.e.Screen(j.ID))
			}
			idlePass(v)
			if got := v.status(t, j.ID); got.Status != "ready" {
				t.Fatalf("%q (%s)", got.Status, got.Message)
			}
		})
	}
}

func TestSchedulerOffUnparksAfterTheServerIsCleared(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	check(v, t, j.ID, set)
	set.ScreenURL, set.SchedulerEnabled = "", false
	_ = v.st.SaveSettings(set)
	v.fake.queueItems = nil
	for _, it := range completed() {
		b, _ := json.Marshal(it)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		v.fake.queueItems = append(v.fake.queueItems, m)
	}
	v.e.advancePassed(context.Background())
	if q.category() != "btn" {
		t.Fatalf("category %q", q.category())
	}
	v.e.advancePassed(context.Background())
	if got := v.status(t, j.ID); got.Status != "ready" || len(v.fake.deleted) != 0 {
		t.Fatalf("%q (%s)", got.Status, got.Message)
	}
}

func TestDeletingAJobCleansUpEvenIfTheRequestIsCancelled(t *testing.T) {
	v, q, _, j, set := parkedEnv(t, "A, a logo")
	fakeFrames(t, nil)
	check(v, t, j.ID, set)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := v.e.DeleteJob(ctx, j.ID, true); err != nil {
		t.Fatal(err)
	}
	if q.category() != "seed-btn" {
		t.Fatalf("category %q", q.category())
	}
}

func TestIdleAdvanceSurvivesAPanic(t *testing.T) {
	v, _, j, set := offEnv(t, "D")
	fakeFrames(t, nil)
	pass(v, t, j.ID, set, completed())
	v.e.screenWG.Wait()
	panicked := false
	v.e.killpoint = func(string) { panicked = true; panic("boom") }
	v.st.SetKV(manualKey(j.ID), "1")
	idlePass(v)
	if !panicked {
		t.Fatal("the replacement was never reached")
	}
}

func TestFilesNoteAdmitsAPartialImport(t *testing.T) {
	if filesNote(store.Job{}) != "your files were not touched" || strings.Contains(filesNote(store.Job{Deleted: 1}), "not touched") {
		t.Fatal("wrong note")
	}
}

func TestSchedulerOffOneOffRunLeavesOtherJobsAtReady(t *testing.T) {
	fakeFrames(t, nil)
	v, _, j, set := offEnv(t, "D")
	pass(v, t, j.ID, set, completed())
	v.e.screenWG.Wait()
	v.e.saveOnce(Once{Active: true, Limit: 1})
	if got := pass(v, t, j.ID, set, completed()); got.Status != "ready" || len(v.fake.deleted) != 0 {
		t.Fatalf("%q (%s), deleted %v", got.Status, got.Message, v.fake.deleted)
	}
}

func TestSchedulerOffRetriesAFailedImportAfterDelete(t *testing.T) {
	fakeFrames(t, nil)
	v, _, j, set := offEnv(t, "D")
	pass(v, t, j.ID, set, completed())
	v.e.screenWG.Wait()
	v.st.SetKV(manualKey(j.ID), "1")
	v.fake.failImport = 1
	idlePass(v)
	if got := v.status(t, j.ID); got.Status != "importing" || got.ImportCmd != 0 || len(v.fake.deleted) == 0 {
		t.Fatalf("setup: %q cmd %d (%s)", got.Status, got.ImportCmd, got.Message)
	}
	idlePass(v)
	if got := v.status(t, j.ID); got.ImportCmd == 0 {
		t.Fatalf("import not retried: %q (%s)", got.Status, got.Message)
	}
}

func TestSchedulerOffRetriesAFailedPark(t *testing.T) {
	for _, answer := range []string{"A, MTV", "D"} {
		t.Run(answer, func(t *testing.T) {
			fakeFrames(t, nil)
			v, _, j, set := offEnv(t, answer)
			q := newFakeQbit(t, "btn", 1)
			j.DownloadID = "d"
			if err := v.st.UpdateJob(j); err != nil {
				t.Fatal(err)
			}
			v.e.Qbit = nil // the move fails before anything is recorded
			pass(v, t, j.ID, set, completed())
			v.e.screenWG.Wait()
			v.e.Qbit = q.client()
			if answer == "D" { // still unfinished when the next idle pass comes
				r := v.e.Screen(j.ID)
				r.Status, r.Done, r.RetryAt = "error", nil, time.Now().Add(time.Hour).Unix()
				v.e.saveScreen(j.ID, r)
			}
			idlePass(v)
			got := v.status(t, j.ID)
			if q.category() != DefaultReviewCategory || strings.Contains(got.Message, "WARNING") {
				t.Fatalf("category %q, %q (%s)", q.category(), got.Status, got.Message)
			}
		})
	}
}
