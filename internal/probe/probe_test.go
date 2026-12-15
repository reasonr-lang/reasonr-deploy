package probe

import (
	"context"
	"net/http"
	"net/http/httptest"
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
