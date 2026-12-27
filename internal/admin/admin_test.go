package admin

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Bendifallah-Rami/bawaba/internal/auth"
	"github.com/Bendifallah-Rami/bawaba/internal/testdb"
)

const token = "a-long-admin-token"

type server struct {
	t    *testing.T
	url  string
	pool *pgxpool.Pool
}

func newServer(t *testing.T) *server {
	t.Helper()
	pool := testdb.New(t)
	h, err := Handler(pool, token)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return &server{t: t, url: s.URL, pool: pool}
}

func (s *server) exec(sql string) {
	s.t.Helper()
	if _, err := s.pool.Exec(s.t.Context(), sql); err != nil {
		s.t.Fatal(err)
	}
}

// call sends a request, checks the status and decodes the answer into result.
func (s *server) call(method, path, token, body string, want int, result any) {
	s.t.Helper()
	req, err := http.NewRequest(method, s.url+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	if resp.StatusCode != want {
		s.t.Errorf("%s %s %s: got %d %s, want %d", method, path, body, resp.StatusCode, data, want)
		return
	}
	if result != nil {
		if err := json.Unmarshal(data, result); err != nil {
			s.t.Error(err)
		}
	}
}

func TestToken(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	for _, wrong := range []string{"", "wrong", token + "x", token[:len(token)-1]} {
		s.call("GET", "/admin/api/usage", wrong, "", http.StatusUnauthorized, nil)
		s.call("GET", "/admin/api/keys", wrong, "", http.StatusUnauthorized, nil)
		s.call("POST", "/admin/api/keys", wrong, `{"tenant":"x"}`, http.StatusUnauthorized, nil)
		s.call("DELETE", "/admin/api/keys/1", wrong, "", http.StatusUnauthorized, nil)
		s.call("PUT", "/admin/api/tenants/1/budget", wrong, `{"monthly_limit_usd":"1"}`, http.StatusUnauthorized, nil)
	}
	s.call("GET", "/admin/", "", "", http.StatusOK, nil) // the page holds no data
	if _, err := Handler(s.pool, "short"); err == nil {
		t.Error("a short token was accepted")
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	s.exec(`
INSERT INTO tenants (name) VALUES ('acme'), ('empty');
INSERT INTO budgets VALUES (1, 5);
INSERT INTO api_keys (tenant_id, key_hash) VALUES (1, sha256('a')), (1, sha256('b'));
INSERT INTO usage_events (request_id, api_key_id, model_id, input_tokens, output_tokens, cost_usd, latency_ms, status, created_at) VALUES
  (gen_random_uuid(), 1, 1, 10, 20, 0.1, 100, 'completed', '2026-11-30 23:59:59.9+00'), -- the month before
  (gen_random_uuid(), 1, 1, 10, 20, 0.1, 100, 'completed', '2026-12-01 00:00:00+00'),
  (gen_random_uuid(), 2, 1, 10, 20, 0.2, 300, 'failed',    '2026-12-31 23:59:59.9+00'),
  (gen_random_uuid(), 1, 2, 10, 20, 0.4, 100, 'cancelled', '2026-12-31 12:00:00+00'),
  (gen_random_uuid(), 1, 1, 10, 20, 0.1, 100, 'completed', '2027-01-01 00:00:00+00')`) // the month after

	var r report
	s.call("GET", "/admin/api/usage?month=2026-12", token, "", http.StatusOK, &r)
	if len(r.Tenants) != 2 || len(r.Models) != 2 || len(r.Days) != 31 || len(r.Recent) != 3 {
		t.Fatalf("got %d tenants, %d models, %d days, %d recent", len(r.Tenants), len(r.Models), len(r.Days), len(r.Recent))
	}
	acme, empty := r.Tenants[0], r.Tenants[1]
	// With floats, 0.1 + 0.2 + 0.4 would not be exactly 0.7.
	if acme.Name != "acme" || acme.CostUSD != "0.700000000000" || acme.Requests != 3 || acme.Failed != 1 ||
		acme.InputTokens != 30 || acme.OutputTokens != 60 || acme.LimitUSD == nil || *acme.LimitUSD != "5.000000" {
		t.Errorf("acme: %+v", acme)
	}
	if empty.Requests != 0 || empty.CostUSD != "0" || empty.LimitUSD != nil {
		t.Errorf("empty: %+v", empty)
	}
	if first, last := r.Days[0], r.Days[30]; first.Requests != 1 || last.Day != "2026-12-31" || last.Requests != 2 || last.CostUSD != "0.600000000000" {
		t.Errorf("days: %+v %+v", first, last)
	}
	if m := r.Models[0]; m.Name != "fake-backup" || r.Models[1].MedianMS != 200 {
		t.Errorf("models: %+v", r.Models)
	}
	s.call("GET", "/admin/api/usage?month=2026-02", token, "", http.StatusOK, &r)
	if len(r.Days) != 28 || len(r.Recent) != 0 {
		t.Errorf("February: %d days, %d recent", len(r.Days), len(r.Recent))
	}
	s.call("GET", "/admin/api/usage?month=december", token, "", http.StatusBadRequest, nil)
}

func TestKeys(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	var created struct{ Key string }
	s.call("POST", "/admin/api/keys", token, `{"tenant":" acme ","limit_per_minute":10}`, http.StatusCreated, &created)

	// The gateway accepts the new key, and refuses it right after it is revoked.
	gateway := httptest.NewServer(auth.RequireKey(s.pool, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})))
	defer gateway.Close()
	client := &server{t: t, url: gateway.URL}
	client.call("GET", "/", created.Key, "", http.StatusOK, nil)

	var raw json.RawMessage
	s.call("GET", "/admin/api/keys", token, "", http.StatusOK, &raw)
	var keys []keyInfo
	if err := json.Unmarshal(raw, &keys); err != nil || len(keys) != 1 || keys[0].Tenant != "acme" || *keys[0].LimitPerMinute != 10 {
		t.Fatalf("keys: %s", raw)
	}
	if strings.Contains(string(raw), created.Key) || strings.Contains(string(raw), "hash") {
		t.Error("the list shows a secret")
	}

	path := fmt.Sprintf("/admin/api/keys/%d", keys[0].ID)
	s.call("DELETE", path, token, "", http.StatusNoContent, nil)
	client.call("GET", "/", created.Key, "", http.StatusUnauthorized, nil)
	s.call("DELETE", path, token, "", http.StatusNotFound, nil)

	s.exec(`UPDATE tenants SET status = 'suspended'`)
	s.call("POST", "/admin/api/keys", token, `{"tenant":"acme"}`, http.StatusConflict, nil)
	for _, bad := range []string{`{"tenant":" "}`, `{"tenant":"x","limit_per_minute":-1}`, `{"tenant":"x","typo":1}`, `no`} {
		s.call("POST", "/admin/api/keys", token, bad, http.StatusBadRequest, nil)
	}
}

func TestBudget(t *testing.T) {
	t.Parallel()
	s := newServer(t)
	s.exec(`INSERT INTO tenants (name) VALUES ('acme')`)
	limit := func() string {
		var r report
		s.call("GET", "/admin/api/usage", token, "", http.StatusOK, &r)
		if len(r.Tenants) != 1 || r.Tenants[0].LimitUSD == nil {
			return "none"
		}
		return *r.Tenants[0].LimitUSD
	}
	set := func(body string, want int) {
		t.Helper()
		s.call("PUT", "/admin/api/tenants/1/budget", token, body, want, nil)
	}

	set(`{"monthly_limit_usd":"10"}`, http.StatusNoContent)
	set(`{"monthly_limit_usd":"2.5"}`, http.StatusNoContent)
	for _, bad := range []string{`"0"`, `"0.000"`, `"-1"`, `"abc"`, `"1e9"`, `""`, `"NaN"`, `5`} {
		set(`{"monthly_limit_usd":`+bad+`}`, http.StatusBadRequest)
	}
	set(`{"monthly_limit":"3"}`, http.StatusBadRequest) // a typing mistake must not remove the budget
	set(`{}`, http.StatusBadRequest)
	if got := limit(); got != "2.500000" {
		t.Errorf("limit is %s, want 2.5", got)
	}
	set(`{"monthly_limit_usd":null}`, http.StatusNoContent)
	if got := limit(); got != "none" {
		t.Errorf("limit is %s, want none", got)
	}
	s.call("PUT", "/admin/api/tenants/999/budget", token, `{"monthly_limit_usd":"1"}`, http.StatusNotFound, nil)
}
