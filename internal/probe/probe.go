// Package probe measures an update's downtime (compiler plan 0046, Z0): it
// sends the environment's real API a steady load while the update is
// applied and counts what a user would see. A request is repeated as the
// apps repeat it (a lost connection or 502–504, for about 6 s, a command
// with its idempotency key); only a request that fails after that is a
// failed action.
package probe

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is a platform's probe (deploy/probe.yaml).
type Config struct {
	// URL is the environment's API: its app domain.
	URL string `yaml:"url"`
	// Token gets a bearer token by OAuth client credentials; nil — none.
	Token *Token `yaml:"token"`
	// Rate is the requests a second, spread over Requests in turn.
	Rate float64 `yaml:"rate"`
	// Requests are what a user does: {id} in a path or a body is a fresh
	// UUID, {n} the request's number, {me} the subject of the token (the
	// signed-in person's id).
	Requests []Request `yaml:"requests"`
}

// Token is OAuth's client credentials grant, the client's secret in an
// environment variable; with User, the password grant of a person (a test
// user of the environment), the password in PasswordEnv.
type Token struct {
	URL         string `yaml:"url"`
	Client      string `yaml:"client"`
	SecretEnv   string `yaml:"secretEnv"`
	User        string `yaml:"user"`
	PasswordEnv string `yaml:"passwordEnv"`
	// Renew signs in again at least this often (people signing in during
	// the update: an identity provider's stop shows); 0 — when the token
	// expires.
	Renew time.Duration `yaml:"renew"`
}

// Request is one request of the load.
type Request struct {
	Method string `yaml:"method"`
	Path   string `yaml:"path"`
	Body   string `yaml:"body"`
	// Expect is text the answer holds when the action did what it does
	// (expanded as the path): an answer without it — a refusal, an empty
	// read of data the update lost — is a failed action.
	Expect string `yaml:"expect"`
}

// Load reads a probe's configuration.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if c.URL == "" || len(c.Requests) == 0 {
		return nil, fmt.Errorf("%s: a probe needs its url and requests", path)
	}
	if c.Rate <= 0 {
		c.Rate = 10
	}
	return &c, nil
}

// Reach sends the load to api and asks for the token at sso — a scheme and
// a host, the token's path kept — instead of the configuration's: the
// environment reached another way than its users reach it (from inside a
// cluster, where the port forwarded from outside reaches one process
// only). "" keeps the configuration's.
func (c *Config) Reach(api, sso string) error {
	if api != "" {
		c.URL = api
	}
	if sso == "" || c.Token == nil {
		return nil
	}
	to, err := url.Parse(sso)
	if err != nil || to.Host == "" {
		return fmt.Errorf("--sso: a scheme and a host, not %q", sso)
	}
	u, err := url.Parse(c.Token.URL)
	if err != nil {
		return err
	}
	u.Scheme, u.Host = to.Scheme, to.Host
	c.Token.URL = u.String()
	return nil
}

// Waits are the waits between a request's attempts: the apps' (the
// core's retryWaits).
var Waits = []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond, 3200 * time.Millisecond}

// Report is what the probe saw.
type Report struct {
	Requests int `json:"requests"`
	// Failed are the actions a user saw fail: after the apps' repeats.
	Failed int `json:"failed"`
	// Repeated are the requests that needed a repeat to pass.
	Repeated int `json:"repeated"`
	// P50 and P99 are the latencies of the actions, repeats included.
	P50 time.Duration `json:"p50"`
	P99 time.Duration `json:"p99"`
	// Gap is the longest stretch without a request passing at once.
	Gap time.Duration `json:"gap"`
	// Errors are the failed actions' last errors, the first ten.
	Errors []string `json:"errors,omitempty"`
	// Slowest are the five slowest actions, with the time they waited for
	// a sign-in: what made p99.
	Slowest []string `json:"slowest,omitempty"`
}

// MarshalJSON writes the durations as Go writes them (1.5s, 30ms).
func (r Report) MarshalJSON() ([]byte, error) {
	type plain Report
	return json.Marshal(struct {
		plain
		P50 string `json:"p50"`
		P99 string `json:"p99"`
		Gap string `json:"gap"`
	}{plain(r), r.P50.Round(time.Millisecond).String(), r.P99.Round(time.Millisecond).String(), r.Gap.Round(time.Millisecond).String()})
}

// Passed reports whether the update had no downtime: no failed action and
// p99 within the budget.
func (r *Report) Passed(p99 time.Duration) bool { return r.Failed == 0 && r.P99 <= p99 }

// Run sends the load until ctx ends.
func Run(ctx context.Context, c *Config, client *http.Client) (*Report, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	tok := &tokens{cfg: c.Token, client: client}
	var (
		mu       sync.Mutex
		rep      Report
		lat      []time.Duration
		slow     []slowAction
		lastOK   = time.Now()
		wg       sync.WaitGroup
		interval = time.Duration(float64(time.Second) / c.Rate)
	)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for n := 0; ; n++ {
		select {
		case <-ctx.Done():
			wg.Wait()
			slices.Sort(lat)
			if len(lat) > 0 {
				rep.P50 = lat[len(lat)/2]
				rep.P99 = lat[min(len(lat)-1, len(lat)*99/100)]
			}
			slices.SortFunc(slow, func(a, b slowAction) int { return cmp.Compare(b.took, a.took) })
			for _, a := range slow[:min(5, len(slow))] {
				rep.Slowest = append(rep.Slowest, a.String())
			}
			if g := time.Since(lastOK); g > rep.Gap {
				rep.Gap = g
			}
			return &rep, nil
		case <-tick.C:
		}
		r := c.Requests[n%len(c.Requests)]
		wg.Add(1)
		go func(n int, r Request) {
			defer wg.Done()
			start := time.Now()
			attempts, signIn, err := do(context.WithoutCancel(ctx), client, tok, c.URL, r, n)
			took := time.Since(start)
			mu.Lock()
			defer mu.Unlock()
			rep.Requests++
			lat = append(lat, took)
			slow = append(slow, slowAction{r.Method + " " + r.Path, start, took, signIn})
			switch {
			case err != nil:
				rep.Failed++
				if len(rep.Errors) < 10 {
					rep.Errors = append(rep.Errors, fmt.Sprintf("%s %s: %v", r.Method, r.Path, err))
				}
			case attempts > 1:
				rep.Repeated++
			default:
				if g := start.Sub(lastOK); g > rep.Gap {
					rep.Gap = g
				}
				if start.After(lastOK) {
					lastOK = start
				}
			}
		}(n, r)
	}
}

// slowAction is an action's time, for the report's slowest.
type slowAction struct {
	what   string
	at     time.Time
	took   time.Duration
	signIn time.Duration
}

func (a slowAction) String() string {
	return fmt.Sprintf("%s at %s: %s (signing in %s)", a.what, a.at.UTC().Format("15:04:05.000"),
		a.took.Round(time.Millisecond), a.signIn.Round(time.Millisecond))
}

// do sends one action as the apps do: repeated with its idempotency key.
// It also returns the time it waited for a sign-in.
func do(ctx context.Context, client *http.Client, tok *tokens, base string, r Request, n int) (_ int, signIn time.Duration, _ error) {
	id := uuid()
	expand := func(s, me string) string {
		return strings.NewReplacer("{id}", id, "{n}", fmt.Sprint(n), "{me}", me).Replace(s)
	}
	key := uuid()
	var last error
	for attempt := 0; ; attempt++ {
		at := time.Now()
		t, err := tok.get(ctx)
		signIn += time.Since(at)
		if err != nil {
			last = err
		} else {
			me := subject(t)
			req, err := http.NewRequestWithContext(ctx, r.Method, strings.TrimSuffix(base, "/")+expand(r.Path, me), strings.NewReader(expand(r.Body, me)))
			if err != nil {
				return attempt + 1, signIn, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Idempotency-Key", key)
			if t != "" {
				req.Header.Set("Authorization", "Bearer "+t)
			}
			resp, err := client.Do(req)
			if err == nil {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				switch {
				case resp.StatusCode == 502 || resp.StatusCode == 503 || resp.StatusCode == 504:
					last = fmt.Errorf("HTTP %d", resp.StatusCode)
				case resp.StatusCode >= 500:
					return attempt + 1, signIn, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
				case r.Expect != "" && !strings.Contains(string(body), expand(r.Expect, me)):
					return attempt + 1, signIn, fmt.Errorf("HTTP %d without %q: %s", resp.StatusCode, expand(r.Expect, me), strings.TrimSpace(string(body)))
				default:
					return attempt + 1, signIn, nil // an answer, a business error included, is not downtime
				}
			} else {
				last = err
			}
		}
		if attempt >= len(Waits) {
			return attempt + 1, signIn, last
		}
		time.Sleep(Waits[attempt])
	}
}

type tokens struct {
	cfg    *Token
	client *http.Client
	mu     sync.Mutex
	value  string
	until  time.Time
}

func (t *tokens) get(ctx context.Context) (string, error) {
	if t.cfg == nil {
		return "", nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.value != "" && time.Now().Before(t.until) {
		return t.value, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {t.cfg.Client}}
	if t.cfg.SecretEnv != "" {
		form.Set("client_secret", os.Getenv(t.cfg.SecretEnv))
	}
	if t.cfg.User != "" {
		form.Set("grant_type", "password")
		form.Set("username", t.cfg.User)
		form.Set("password", os.Getenv(t.cfg.PasswordEnv))
	}
	req, err := http.NewRequestWithContext(ctx, "POST", t.cfg.URL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := t.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("token: %v", err)
	}
	defer resp.Body.Close()
	var out struct {
		Token   string `json:"access_token"`
		Expires int    `json:"expires_in"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil || out.Token == "" {
		return "", fmt.Errorf("token: HTTP %d", resp.StatusCode)
	}
	t.value, t.until = out.Token, time.Now().Add(time.Duration(max(out.Expires-30, 10))*time.Second)
	if r := t.cfg.Renew; r > 0 && time.Now().Add(r).Before(t.until) {
		t.until = time.Now().Add(r)
	}
	return t.value, nil
}

// subject is a JWT's sub: "" for another token.
func subject(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	_ = json.Unmarshal(payload, &claims)
	return claims.Sub
}

func uuid() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
