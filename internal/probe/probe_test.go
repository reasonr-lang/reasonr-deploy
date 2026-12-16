package probe

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A process restarting answers 503 for a moment: the apps' repeats carry
// the actions over it, so none fails; a stop longer than the repeats fails
// actions, and the probe says so.
func TestProbe(t *testing.T) {
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}))
	defer srv.Close()
	c := &Config{URL: srv.URL, Rate: 50, Requests: []Request{{Method: "POST", Path: "/api/Order/{id}/Place", Body: `{"n":{n}}`}, {Method: "GET", Path: "/readyz"}}}

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	go func() {
		time.Sleep(400 * time.Millisecond)
		down.Store(true) // a restart
		time.Sleep(300 * time.Millisecond)
		down.Store(false)
	}()
	rep, err := Run(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed != 0 || rep.Repeated == 0 || !rep.Passed(2*time.Second) {
		t.Fatalf("a short restart: %+v", rep)
	}

	defer func(w []time.Duration) { Waits = w }(Waits)
	Waits = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond}
	down.Store(true) // a stop
	ctx, cancel = context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	rep, err = Run(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Failed == 0 || rep.Passed(2*time.Second) || len(rep.Errors) == 0 {
		t.Fatalf("a stop: %+v", rep)
	}
}

// The signed-in person's actions: {me} is the token's subject; Reach moves
// the API and the token's host, its path kept.
func TestMe(t *testing.T) {
	var paths []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/realms/default/protocol/openid-connect/token" {
			if r.FormValue("grant_type") != "password" || r.FormValue("username") != "rider" || r.FormValue("password") != "pw" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			claims := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"rider-1"}`))
			_, _ = w.Write([]byte(`{"access_token":"h.` + claims + `.s","expires_in":300}`))
			return
		}
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	t.Setenv("PROBE_PASSWORD", "pw")
	c := &Config{URL: "http://app.example.com", Rate: 50,
		Token:    &Token{URL: "http://sso.example.com/realms/default/protocol/openid-connect/token", Client: "probe", User: "rider", PasswordEnv: "PROBE_PASSWORD"},
		Requests: []Request{{Method: "GET", Path: "/riders/{me}"}}}
	if err := c.Reach(srv.URL, srv.URL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	rep, err := Run(ctx, c, nil)
	if err != nil || rep.Failed != 0 || len(paths) == 0 || paths[0] != "/riders/rider-1" {
		t.Fatalf("%+v %v: paths %v", rep, err, paths)
	}
	// Renew: a sign-in at least that often, though the token lives 300 s.
	c.Token.Renew = time.Second
	tok := &tokens{cfg: c.Token, client: http.DefaultClient}
	if _, err := tok.get(context.Background()); err != nil {
		t.Fatal(err)
	}
	if time.Until(tok.until) > time.Second {
		t.Fatalf("the next sign-in in %s, renew 1s", time.Until(tok.until))
	}
	// An answer without what the action does is a failed action: the
	// person's data gone answers 200 too.
	c.Requests = []Request{{Method: "GET", Path: "/riders/{me}", Expect: `"rider":"{me}"`}}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if rep, err := Run(ctx2, c, nil); err != nil || rep.Failed == 0 {
		t.Fatalf("an answer without the expected: %+v %v", rep, err)
	}
	if err := c.Reach("", "sso.example.com"); err == nil {
		t.Fatal("--sso without a scheme is taken")
	}
}

func TestReportJSON(t *testing.T) {
	out, err := json.Marshal(Report{Requests: 2, P50: 4193625, P99: 1500 * time.Millisecond, Gap: 100546958})
	if err != nil || string(out) != `{"requests":2,"failed":0,"repeated":0,"p50":"4ms","p99":"1.5s","gap":"101ms"}` {
		t.Fatalf("%s %v", out, err)
	}
}
