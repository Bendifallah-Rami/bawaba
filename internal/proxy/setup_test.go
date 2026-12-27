package proxy

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/Bendifallah-Rami/bawaba/internal/apikey"
	"github.com/Bendifallah-Rami/bawaba/internal/auth"
	"github.com/Bendifallah-Rami/bawaba/internal/budget"
	"github.com/Bendifallah-Rami/bawaba/internal/cache"
	"github.com/Bendifallah-Rami/bawaba/internal/database"
	"github.com/Bendifallah-Rami/bawaba/internal/provider"
	"github.com/Bendifallah-Rami/bawaba/internal/ratelimit"
	"github.com/Bendifallah-Rami/bawaba/internal/usage"
)

func TestMain(m *testing.M) {
	firstByteTimeout = 400 * time.Millisecond
	idleTimeout = 400 * time.Millisecond
	answerTimeout = 800 * time.Millisecond
	os.Exit(m.Run())
}

// gateway is a complete gateway for one test. Only the AI models and Redis are
// fake. PostgreSQL is real, in a temporary schema, so no real table is touched.
type gateway struct {
	t       *testing.T
	url     string
	pool    *pgxpool.Pool
	redis   *miniredis.Miniredis // what Redis really contains
	network *network             // the connection between the gateway and Redis
	main    *fakeModel           // first model of the route "smart"
	backup  *fakeModel           // second model
}

const (
	budgetKey = "key-with-budget"
	freeKey   = "key-without-budget"
)

func newGateway(t *testing.T, budgetUSD string) *gateway {
	t.Helper()
	g := &gateway{t: t, pool: testDatabase(t), redis: miniredis.RunT(t)}
	g.network = newNetwork(t, g.redis.Addr())
	g.main, g.backup = newFakeModel(t), newFakeModel(t)

	// Both keys have a rate limit, so that this part also runs without Redis.
	g.exec(`INSERT INTO tenants (name) VALUES ('with budget'), ('without budget')`)
	g.exec(`INSERT INTO api_keys (tenant_id, key_hash, rate_limit_per_minute) VALUES (1, $1, 10000), (2, $2, 10000)`,
		apikey.Hash(budgetKey), apikey.Hash(freeKey))
	g.exec(`INSERT INTO budgets (tenant_id, monthly_limit_usd) VALUES (1, $1::text::numeric)`, budgetUSD)

	client, err := database.ConnectRedis(t.Context(), "redis://"+g.network.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })

	budgets := budget.New(g.pool, client)
	queue := usage.NewQueue(g.pool, budgets)
	t.Cleanup(queue.Close)

	chat := ChatHandler(Options{
		Pool: g.pool, Budgets: budgets, Usage: queue, Cache: cache.New(client),
		Providers: map[string]provider.Provider{
			"fake":        provider.NewOpenAI(g.main.url, ""),
			"fake-backup": provider.NewOpenAI(g.backup.url, ""),
		},
	})
	server := httptest.NewServer(auth.RequireKey(g.pool, ratelimit.Limit(client, chat)))
	t.Cleanup(server.Close)
	g.url = server.URL
	return g
}

// testDatabase creates a schema with our tables and removes it after the test.
func testDatabase(t *testing.T) *pgxpool.Pool {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		env, _ := godotenv.Read("../../.env")
		url = env["DATABASE_URL"]
	}
	if url == "" {
		t.Skip("DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal("DATABASE_URL is not valid") // the error could show the password
	}
	schema := fmt.Sprintf("bawaba_test_%d", rand.Uint64())
	config.MaxConns = 4 // tests run in parallel, and PostgreSQL accepts 100 connections
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error("cannot remove test schema:", err)
		}
		pool.Close()
	})

	files, err := filepath.Glob("../../migrations/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatal("no migrations found", err)
	}
	script := "CREATE SCHEMA " + schema + ";"
	for _, file := range append(files, "../../seeds/dev.sql") {
		sql, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		up, _, _ := strings.Cut(string(sql), "-- +goose Down")
		script += up
	}
	if _, err := pool.Exec(t.Context(), script); err != nil {
		t.Fatal(err)
	}
	return pool
}

func (g *gateway) exec(sql string, args ...any) {
	g.t.Helper()
	if _, err := g.pool.Exec(g.t.Context(), sql, args...); err != nil {
		g.t.Fatal(err)
	}
}

// answer is what the client received.
type answer struct {
	status   int
	body     string
	complete bool // the connection was not cut
	took     time.Duration
}

func (g *gateway) ask(key string, stream bool) answer {
	body := fmt.Sprintf(`{"model":"smart","stream":%t,"max_tokens":50,"messages":[{"role":"user","content":"Say hello"}]}`, stream)
	req, err := http.NewRequest(http.MethodPost, g.url, strings.NewReader(body))
	if err != nil {
		g.t.Error(err)
		return answer{}
	}
	req.Header.Set("Authorization", "Bearer "+key)

	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Error(err)
		return answer{}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return answer{status: resp.StatusCode, body: string(data), complete: err == nil, took: time.Since(start)}
}

// saved waits for n usage rows and returns the status and output of the last one.
func (g *gateway) saved(n int) (status string, output int) {
	g.t.Helper()
	g.eventually(fmt.Sprintf("%d usage rows", n), func() bool {
		var rows int
		err := g.pool.QueryRow(g.t.Context(), `SELECT count(*) FROM usage_events`).Scan(&rows)
		return err == nil && rows == n
	})
	err := g.pool.QueryRow(g.t.Context(),
		`SELECT status, output_tokens FROM usage_events ORDER BY id DESC LIMIT 1`).Scan(&status, &output)
	if err != nil {
		g.t.Fatal(err)
	}
	return status, output
}

// spent returns what tenant 1 really spent, in nano-dollars.
func (g *gateway) spent() (nano int) {
	g.t.Helper()
	err := g.pool.QueryRow(g.t.Context(), `SELECT COALESCE(sum(ceil(cost_usd * 1000000000)), 0)::bigint
		FROM usage_events u JOIN api_keys k ON k.id = u.api_key_id WHERE k.tenant_id = 1`).Scan(&nano)
	if err != nil {
		g.t.Fatal(err)
	}
	return nano
}

// counter returns the money that Redis counts for tenant 1.
func (g *gateway) counter() string {
	value, _ := g.redis.Get("budget:1:" + time.Now().UTC().Format("2006-01"))
	return value
}

func (g *gateway) counterMatches() {
	g.t.Helper()
	want := fmt.Sprint(g.spent())
	g.eventually("budget counter = "+want, func() bool { return g.counter() == want })
}

func (g *gateway) eventually(what string, ok func() bool) {
	g.t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	g.t.Fatalf("never happened: %s (budget counter is %q)", what, g.counter())
}

// fakeModel is an AI model whose behaviour each test chooses.
type fakeModel struct {
	url    string
	calls  atomic.Int32
	behave http.HandlerFunc // set it before the first request
}

func newFakeModel(t *testing.T) *fakeModel {
	m := &fakeModel{behave: words("backup", 3, done)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.calls.Add(1)
		io.Copy(io.Discard, r.Body) // Go notices that the caller left only after this
		m.behave(w, r)
	}))
	t.Cleanup(server.Close)
	m.url = server.URL
	return m
}

// words streams the same word n times, then continues with next.
func words(word string, n int, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range n {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", word+" ")
			http.NewResponseController(w).Flush()
		}
		next(w, r)
	}
}

// How a model can end.
func done(w http.ResponseWriter, _ *http.Request) { // correctly
	fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":3}}\n\ndata: [DONE]\n\n")
}
func silent(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }        // connected, but sends nothing more
func crash(http.ResponseWriter, *http.Request)      { panic(http.ErrAbortHandler) } // the connection breaks
func stopEarly(http.ResponseWriter, *http.Request)  {}                              // a normal end, but without [DONE]
func slowly(d time.Duration, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(d)
		next(w, r)
	}
}

// network sits between the gateway and Redis, so a test can break it.
type network struct {
	addr, target string

	mu       sync.Mutex
	listener net.Listener
	conns    []net.Conn
	frozen   chan struct{} // closed = data passes
}

func newNetwork(t *testing.T, target string) *network {
	n := &network{addr: "127.0.0.1:0", target: target, frozen: make(chan struct{})}
	close(n.frozen)
	n.start(t)
	n.addr = n.listener.Addr().String()
	t.Cleanup(n.stop)
	return n
}

// start accepts connections, also after stop.
func (n *network) start(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp", n.addr)
	if err != nil {
		t.Fatal(err)
	}
	n.mu.Lock()
	n.listener = listener
	n.mu.Unlock()
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", n.target)
			if err != nil {
				client.Close()
				continue
			}
			n.mu.Lock()
			n.conns = append(n.conns, client, server)
			n.mu.Unlock()
			go n.copy(server, client)
			go n.copy(client, server)
		}
	}()
}

// stop cuts every connection and refuses new ones, like a stopped Redis.
func (n *network) stop() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.listener.Close()
	for _, c := range n.conns {
		c.Close()
	}
	n.conns = nil
}

// freeze keeps connections open but lets nothing through, like a Redis that hangs.
func (n *network) freeze() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.frozen = make(chan struct{})
}

func (n *network) unfreeze() {
	n.mu.Lock()
	defer n.mu.Unlock()
	close(n.frozen)
}

func (n *network) copy(dst, src net.Conn) {
	defer dst.Close()
	defer src.Close()
	buf := make([]byte, 32<<10)
	for {
		size, err := src.Read(buf)
		if err != nil {
			return
		}
		n.mu.Lock()
		frozen := n.frozen
		n.mu.Unlock()
		<-frozen
		if _, err := dst.Write(buf[:size]); err != nil {
			return
		}
	}
}
