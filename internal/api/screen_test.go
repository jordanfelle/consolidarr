package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/jordanfelle/consolidarr/internal/store"
)

func TestScreenEndpointsAndSettings(t *testing.T) {
	a, h := newAPI(t)
	cookie := do(h, "POST", "/api/auth/setup", `{"username":"admin","password":"correct-horse"}`).Result().Cookies()[0]
	jid, err := a.St.AddJob(store.Job{InstID: 1, SeriesID: 1, Season: 1, Title: "Show", Status: "holding"})
	if err != nil {
		t.Fatal(err)
	}
	id := strconv.FormatInt(jid, 10)
	a.St.SetKV("screen:"+id, `{"status":"flagged","findings":[{"file":"/dl/a.mkv","at":1.5,"answer":"A","frame":true}],"fingerprint":"x"}`)
	a.St.SetKV("screenframe:"+id+":0", base64.StdEncoding.EncodeToString([]byte("jpeg")))

	for _, p := range []string{"/screen", "/screen/frames/0"} {
		if w := do(h, "GET", "/api/jobs/"+id+p, ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s without login: %d", p, w.Code)
		}
	}
	var res map[string]any
	w := do(h, "GET", "/api/jobs/"+id+"/screen", "", cookie)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res["status"] != "flagged" || res["fingerprint"] == "x" || res["fingerprint"] == nil {
		t.Fatalf("screen: %d %s", w.Code, w.Body)
	}
	a.St.SetKV("screen:"+id, `{"status":"flagged","findings":[],"fingerprint":"x"}`)
	held, _ := a.St.Job(jid)
	held.Message = "promo check: flagged"
	_ = a.St.UpdateJob(held)
	if w := do(h, "POST", "/api/jobs/"+id+"/approve?screen="+res["fingerprint"].(string), "", cookie); w.Code != http.StatusConflict {
		t.Fatalf("approving findings that have since changed: %d %s", w.Code, w.Body)
	}
	w = do(h, "GET", "/api/jobs/"+id+"/screen/frames/0", "", cookie)
	if w.Code != 200 || w.Body.String() != "jpeg" || w.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("frame: %d %q", w.Code, w.Body)
	}
	if w := do(h, "GET", "/api/jobs/"+id+"/screen/frames/1", "", cookie); w.Code != 404 {
		t.Fatalf("missing frame: %d", w.Code)
	}
	for body, want := range map[string]int{
		`{"screenUrl":"file:///etc/passwd"}`: 422,
		`{"screenUrl":"vision:8080"}`:        422,
		`{"screenTimeoutSec":0}`:             422,
		`{"screenUrl":"http://vision:8080"}`: 200,
	} {
		if w := do(h, "PUT", "/api/settings", body, cookie); w.Code != want {
			t.Errorf("%s: %d, want %d (%s)", body, w.Code, want, w.Body)
		}
	}
	if w := do(h, "DELETE", "/api/jobs/"+id+"?force=1", "", cookie); w.Code != 200 || a.St.KV("screen:"+id) != "" || a.St.KV("screenframe:"+id+":0") != "" {
		t.Fatalf("delete: %d %s, left %q", w.Code, w.Body, a.St.KV("screen:"+id))
	}
}
