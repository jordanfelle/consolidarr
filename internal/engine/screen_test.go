package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	v.e.advance(context.Background(), v.inst, v.c, screened(f), j, completed())
	if got := v.status(t, j.ID); got.Status != "importing" {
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
	for range 2 {
		v.e.advance(context.Background(), v.inst, v.c, screened(f), v.status(t, j.ID), completed())
	}
	got := v.status(t, j.ID)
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
	if err := v.e.ApproveScreen(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	v.e.advance(context.Background(), v.inst, v.c, screened(f), v.status(t, j.ID), completed())
	if got := v.status(t, j.ID); got.Status == "holding" || !v.e.Screen(j.ID).Approved {
		t.Fatalf("after approval: %q (%s)", got.Status, got.Message)
	}
	if err := v.e.ApproveScreen(context.Background(), j.ID); err == nil {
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
			v.e.advance(context.Background(), v.inst, v.c, set, j, completed())
			got := v.status(t, j.ID)
			if got.Status != "holding" || !strings.Contains(got.Message, "could not be completed") || len(v.fake.deleted) != 0 {
				t.Fatalf("status %q (%s), deleted %v", got.Status, got.Message, v.fake.deleted)
			}
			// "Retry now" drops the failed result; an unapproved one is never silently kept or passed.
			v.e.forgetScreen(j.ID)
			fakeFrames(t, nil)
			f.set(200, "D")
			v.e.advance(context.Background(), v.inst, v.c, set, got, completed())
			if got := v.status(t, j.ID); got.Status != "importing" {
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
	token := tokenOf(t, v, j)
	err := v.e.ApproveReview(context.Background(), v.liveInst(), j, token)
	if err == nil || !strings.HasPrefix(err.Error(), screenMessage) || len(v.fake.mappedImports) != 0 || len(v.fake.deleted) != 0 {
		t.Fatalf("err %v, imports %v", err, v.fake.mappedImports)
	}
	if got := v.status(t, j.ID); got.Status != "holding" || !strings.HasPrefix(got.Message, screenMessage) {
		t.Fatalf("status %q (%s)", got.Status, got.Message)
	}
	if err := v.e.ApproveScreen(context.Background(), j.ID); err != nil {
		t.Fatal(err)
	}
	cur := v.status(t, j.ID)
	if err := v.e.ApproveReview(context.Background(), v.liveInst(), cur, tokenOf(t, v, cur)); err != nil || len(v.fake.mappedImports) != 1 {
		t.Fatalf("err %v, imports %v", err, v.fake.mappedImports)
	}
}

func TestScreenFilter(t *testing.T) {
	for answer, want := range map[string]bool{
		"A, the HISTORY logo":              true,
		"**B** - a small logo":             true,
		"(C) Tonight at 9":                 true,
		"C a poster":                       true,
		"D, a show title":                  false,
		"The frame shows nothing":          false,
		"":                                 false,
		"A, the Netflix logo":              false,
		"A: Warner Bros":                   false,
		"C, PREVIOUSLY on":                 false,
		"B, DC Comics":                     false,
		"A, the Some Show logo":            false,
		"B, an ORIGINAL series box":        false,
		"A, Paramount mountain":            false,
		"a lowercase answer is not a pick": false,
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
