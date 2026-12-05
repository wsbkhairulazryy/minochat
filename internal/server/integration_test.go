package server

// End-to-end tests: a real server, a real (throwaway) PostgreSQL database and
// an HTTP client with cookies, like a browser. They need TEST_DATABASE_URL,
// for example:
//   TEST_DATABASE_URL=postgres://minochat:minochat@localhost:5432/minochat?sslmode=disable

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/wsbkhairulazryy/minochat/internal/assistant"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/automation"
	"github.com/wsbkhairulazryy/minochat/internal/conversation"
	"github.com/wsbkhairulazryy/minochat/internal/flow"
	"github.com/wsbkhairulazryy/minochat/internal/integration"
	"github.com/wsbkhairulazryy/minochat/internal/jobs"
	"github.com/wsbkhairulazryy/minochat/internal/knowledge"
	"github.com/wsbkhairulazryy/minochat/internal/monitor"
	"github.com/wsbkhairulazryy/minochat/internal/notify"
	"github.com/wsbkhairulazryy/minochat/internal/org"
	"github.com/wsbkhairulazryy/minochat/internal/platform/database"
	"github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/platform/ratelimit"
	"github.com/wsbkhairulazryy/minochat/internal/platform/secretbox"
	"github.com/wsbkhairulazryy/minochat/internal/platform/storage"
	"github.com/wsbkhairulazryy/minochat/internal/privacy"
	"github.com/wsbkhairulazryy/minochat/internal/realtime"
	"github.com/wsbkhairulazryy/minochat/internal/store"
	"github.com/wsbkhairulazryy/minochat/internal/team"
	"github.com/wsbkhairulazryy/minochat/internal/ticket"
	"github.com/wsbkhairulazryy/minochat/internal/user"
)

// fakeOutbox keeps emails instead of sending them.
type fakeOutbox struct {
	mu   sync.Mutex
	msgs []mail.Message
}

func (o *fakeOutbox) Enqueue(_ context.Context, _ pgx.Tx, m mail.Message) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.msgs = append(o.msgs, m)
	return nil
}

func (o *fakeOutbox) count(to string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := 0
	for _, m := range o.msgs {
		if m.To == to {
			n++
		}
	}
	return n
}

var linkPattern = regexp.MustCompile(`https?://\S+`)

// token returns the token from the newest link emailed to the address.
func (o *fakeOutbox) token(t *testing.T, to string) string {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := len(o.msgs) - 1; i >= 0; i-- {
		if o.msgs[i].To == to {
			u, err := url.Parse(linkPattern.FindString(o.msgs[i].Text))
			if err != nil {
				t.Fatal(err)
			}
			return u.Query().Get("token")
		}
	}
	t.Fatalf("no email to %s", to)
	return ""
}

// fakeBreaches says one known password was in a breach.
type fakeBreaches struct{}

const breachedPassword = "breached passphrase"

func (fakeBreaches) Breached(_ context.Context, pw string) (bool, error) {
	return pw == breachedPassword, nil
}

// clock is a test clock for two-step codes. Each code a test asks for comes
// from a new 30-second step, so codes never collide with the "each code
// works once" rule.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) nextCode(t *testing.T, secret string) string {
	t.Helper()
	c.mu.Lock()
	c.t = c.t.Add(30 * time.Second)
	at := c.t
	c.mu.Unlock()
	code, err := totp.GenerateCodeCustom(secret, at, totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	return code
}

type env struct {
	t      *testing.T
	url    string
	pool   *pgxpool.Pool
	outbox *fakeOutbox
	auth   *auth.Service
	clock  *clock
	hub    *realtime.Memory
	integ  *integration.Service
	// tickets runs the SLA check on demand (tests move the clock).
	tickets *ticket.Service
	files   *storage.Memory
	privacy *privacy.Service
	watcher *monitor.Watcher
	auto    *automation.Service
}

const testMetricsToken = "test-metrics-token-0123456789"

// newEnv creates a fresh database, migrates it and starts the server.
func newEnv(t *testing.T) *env {
	t.Helper()
	baseURL := os.Getenv("TEST_DATABASE_URL")
	if baseURL == "" {
		t.Skip("set TEST_DATABASE_URL to run end-to-end tests")
	}
	ctx := context.Background()

	admin, err := pgx.Connect(ctx, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	dbName := "minochat_test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatal(err)
	}

	cfg, _ := pgxpool.ParseConfig(baseURL)
	cfg.ConnConfig.Database = dbName
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := database.Migrate(ctx, pool, log, "up"); err != nil {
		t.Fatal(err)
	}

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, _ := secretbox.New(base64.StdEncoding.EncodeToString(key))
	outbox := &fakeOutbox{}
	clk := &clock{t: time.Now()}
	authSvc := auth.NewService(auth.Deps{
		Pool: pool, Box: box, Limiter: ratelimit.NewMemory(), Outbox: outbox, Breach: fakeBreaches{},
		BaseURL: "http://minochat.test", Log: log, Now: clk.now,
	})
	// The server needs its own address (the WhatsApp simulator calls it),
	// so start listening first and attach the handler afterwards.
	ts := httptest.NewUnstartedServer(nil)
	ts.Start()

	hub := realtime.NewMemory()
	integ := integration.NewService(pool, box)
	files := storage.NewMemory()
	convs := conversation.NewService(pool, conversation.Options{Hub: hub, Integrations: integ, Files: files, Now: clk.now})
	kb := knowledge.NewService(pool, integ, nil)
	kb.RetryBackoff = 20 * time.Millisecond
	bot := assistant.NewService(pool, kb, convs, log, clk.now)
	notes := notify.NewService(hub, outbox, "http://minochat.test")
	convs.SetNotifier(notes)
	tickets := ticket.NewService(pool, hub, notes, convs, log, clk.now)
	auto := automation.NewService(pool, convs, tickets, notes, log, clk.now)
	auto.Configure("http://minochat.test", false, true)
	priv := privacy.NewService(pool, files, log, clk.now)
	watcher := monitor.NewWatcher(pool, notes, log, 26*time.Hour)
	jobs.BotDelay = 100 * time.Millisecond
	jc, err := jobs.NewClient(pool, jobs.Deps{
		Log: log, Queries: store.New(pool), Conversations: convs, Knowledge: kb, Assistant: bot, Tickets: tickets, Automation: auto, FastPoll: true,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	convs.SetQueue(jobs.Queue{Client: jc})
	kb.SetQueue(jobs.Queue{Client: jc})
	tickets.SetEmitter(jobs.Queue{Client: jc})
	jobsCtx, stopJobs := context.WithCancel(ctx)
	if err := jc.Start(jobsCtx); err != nil {
		t.Fatal(err)
	}

	srv := New(Deps{
		Log: log, Version: "test",
		Options:  Options{Simulator: true, SimulatorDelay: 30 * time.Millisecond},
		Sessions: NewSessionManager(pool, false),
		Queries:  store.New(pool),
		Auth:     authSvc,
		Users:    user.NewService(pool, authSvc),
		Org:      org.NewService(pool),

		Conversations: convs,
		Integrations:  integ,
		Files:         files,
		Knowledge:     kb,
		Assistant:     bot,
		Teams:         team.NewService(pool),
		Tickets:       tickets,
		Automation:    auto,
		Flows:         flow.NewService(pool),
		Privacy:       priv,
		Watcher:       watcher,
		Metrics:       monitor.NewMetrics(pool),
		MetricsToken:  testMetricsToken,
		Hub:           hub,
		Limiter:       ratelimit.NewMemory(),
		BaseURL:       ts.URL,
	})
	ts.Config.Handler = srv.Routes()

	t.Cleanup(func() {
		ts.Close()
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = jc.Stop(stopCtx)
		cancel()
		stopJobs()
		pool.Close()
		_, _ = admin.Exec(ctx, "DROP DATABASE "+dbName+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	return &env{t: t, url: ts.URL, pool: pool, outbox: outbox, auth: authSvc, clock: clk, hub: hub, integ: integ, tickets: tickets, files: files, privacy: priv, watcher: watcher, auto: auto}
}

// browser is an HTTP client with its own cookies.
type browser struct {
	t      *testing.T
	env    *env
	client *http.Client
}

func (e *env) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: e.t, env: e, client: &http.Client{Jar: jar}}
}

type page struct {
	status int
	path   string // where we ended up after redirects
	body   string
}

func (p page) has(s string) bool { return strings.Contains(p.body, s) }

func (b *browser) do(req *http.Request) page {
	b.t.Helper()
	res, err := b.client.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return page{status: res.StatusCode, path: res.Request.URL.Path, body: string(body)}
}

func (b *browser) get(path string) page {
	b.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, b.env.url+path, nil)
	return b.do(req)
}

func (b *browser) post(path string, fields ...string) page {
	b.t.Helper()
	form := url.Values{}
	for i := 0; i+1 < len(fields); i += 2 {
		form.Add(fields[i], fields[i+1])
	}
	req, _ := http.NewRequest(http.MethodPost, b.env.url+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req)
}

// login gives the password only.
func (b *browser) login(email, password string) page {
	b.t.Helper()
	return b.post("/login", "email", email, "password", password)
}

// fullLogin gives the password and then a fresh two-step code.
func (b *browser) fullLogin(email, password, secret string) page {
	b.t.Helper()
	expect(b.t, b.login(email, password), 200, "/login/2fa", "Enter your code")
	return b.post("/login/2fa", "code", b.env.clock.nextCode(b.t, secret))
}

var secretPattern = regexp.MustCompile(`select-all break-all font-mono text-body-sm">([A-Z2-7 ]+)<`)
var recoveryPattern = regexp.MustCompile(`<li class="select-all">([a-z0-9]{5}-[a-z0-9]{5})</li>`)

// setup2FA completes the two-step setup page and returns the secret and the
// recovery codes. Pass the password when moving to a new phone.
func (b *browser) setup2FA(password string) (string, []string) {
	b.t.Helper()
	p := b.get("/account/2fa/setup")
	expect(b.t, p, 200, "/account/2fa/setup", "Scan this code")
	m := secretPattern.FindStringSubmatch(p.body)
	if m == nil {
		b.t.Fatal("secret not shown")
	}
	secret := strings.ReplaceAll(m[1], " ", "")
	fields := []string{"code", b.env.clock.nextCode(b.t, secret)}
	if password != "" {
		fields = append(fields, "password", password)
	}
	done := b.post("/account/2fa/setup", fields...)
	expect(b.t, done, 200, "/account/recovery-codes", "Save your recovery codes")
	var codes []string
	for _, c := range recoveryPattern.FindAllStringSubmatch(done.body, -1) {
		codes = append(codes, c[1])
	}
	if len(codes) != 10 {
		b.t.Fatalf("got %d recovery codes, want 10", len(codes))
	}
	return secret, codes
}

func expect(t *testing.T, p page, status int, path, text string) {
	t.Helper()
	if p.status != status || (path != "" && p.path != path) || (text != "" && !p.has(text)) {
		snippet := p.body
		if i := strings.Index(snippet, "<main"); i > 0 {
			snippet = snippet[i:]
		}
		if len(snippet) > 700 {
			snippet = snippet[:700]
		}
		t.Fatalf("got status %d at %s, want %d at %s containing %q\n%s", p.status, p.path, status, path, text, snippet)
	}
}

const adminEmail = "amina@minochat.test"
const adminPassword = "a long admin passphrase"

// newAdmin creates the first admin like `app create-admin`, opens the link,
// sets the password, logs in and completes the required two-step setup.
func (e *env) newAdmin() (*browser, string) {
	e.t.Helper()
	link, err := e.auth.CreateAdmin(context.Background(), "Mino.AI", "Amina Rahman", adminEmail)
	if err != nil {
		e.t.Fatal(err)
	}
	u, _ := url.Parse(link)
	b := e.browser()
	expect(e.t, b.get(u.RequestURI()), 200, "", "Set your password")
	token := u.Query().Get("token")
	expect(e.t, b.post("/reset-password", "token", token, "password", adminPassword, "confirm", adminPassword),
		200, "/login", "Your password is set")
	expect(e.t, b.login(adminEmail, adminPassword), 200, "/account/2fa/setup", "requires it for everyone")
	secret, _ := b.setup2FA("")
	expect(e.t, b.get("/"), 200, "/inbox", "Inbox")
	return b, secret
}

func TestLoginLogout(t *testing.T) {
	e := newEnv(t)
	b := e.browser()

	expect(t, b.get("/"), 200, "/login", "Log in to MinoChat")
	expect(t, b.get("/users"), 200, "/login", "")

	admin, secret := e.newAdmin()

	expect(t, b.login(adminEmail, "wrong password!!"), 422, "/login", "don&#39;t match")
	expect(t, b.login("nobody@minochat.test", "whatever password"), 422, "/login", "don&#39;t match")

	// The password alone doesn't log you in.
	expect(t, b.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, b.get("/"), 200, "/login", "")

	// Logging in returns to the page that was asked for, never another site.
	expect(t, b.post("/login", "email", adminEmail, "password", adminPassword, "next", "/users"), 200, "/login/2fa", "")
	expect(t, b.post("/login/2fa", "code", e.clock.nextCode(t, secret)), 200, "/users", "Amina Rahman")
	expect(t, b.post("/login", "email", adminEmail, "password", adminPassword, "next", "https://evil.example"), 200, "/login/2fa", "")
	expect(t, b.post("/login/2fa", "code", e.clock.nextCode(t, secret)), 200, "/inbox", "")

	expect(t, admin.get("/audit"), 200, "/audit", "Failed login")
	expect(t, admin.get("/audit"), 200, "/audit", "Reason: wrong password")

	expect(t, b.post("/logout"), 200, "/login", "logged out")
	expect(t, b.get("/"), 200, "/login", "")
}

func TestLoginRateLimit(t *testing.T) {
	e := newEnv(t)
	e.newAdmin()
	b := e.browser()
	for range 5 {
		expect(t, b.login(adminEmail, "wrong password!!"), 422, "", "")
	}
	expect(t, b.login(adminEmail, adminPassword), 429, "/login", "Too many attempts")
}

func TestTwoFactorRequired(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	expect(t, admin.post("/users", "name", "Ben Tan", "email", "ben@minochat.test", "role", "agent"), 200, "/users", "")

	ben := e.browser()
	token := e.outbox.token(t, "ben@minochat.test")
	expect(t, ben.post("/reset-password", "token", token, "password", "bens passphrase", "confirm", "bens passphrase"), 200, "/login", "")

	// Until two-step login is set up, every page leads to the setup page,
	// and the menu offers only logging out.
	setup := ben.login("ben@minochat.test", "bens passphrase")
	expect(t, setup, 200, "/account/2fa/setup", "requires it for everyone")
	if setup.has(`href="/account"`) || setup.has(`aria-label="Main"`) {
		t.Error("navigation shown before two-step setup")
	}
	expect(t, ben.get("/"), 200, "/account/2fa/setup", "")
	expect(t, ben.get("/account"), 200, "/account/2fa/setup", "")
	expect(t, ben.post("/account/password", "current_password", "bens passphrase"), 200, "/account/2fa/setup", "")

	ben.setup2FA("")
	expect(t, ben.get("/"), 200, "/inbox", "Inbox")
	acct := ben.get("/account")
	expect(t, acct, 200, "/account", "Required for everyone")
	if acct.has("/account/2fa/disable") {
		t.Error("two-step login can still be turned off")
	}
}

func TestInviteRolesAndDisable(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()

	// Validation errors are shown on the form.
	expect(t, admin.post("/users", "name", "", "email", "not-an-email", "role", "agent"), 422, "", "Enter a name")
	expect(t, admin.post("/users", "name", "Dup", "email", adminEmail, "role", "agent"), 422, "", "already has an account")

	expect(t, admin.post("/users", "name", "Ben Tan", "email", "Ben@MinoChat.test", "role", "agent"),
		200, "/users", "Invitation sent to ben@minochat.test")
	expect(t, admin.get("/users"), 200, "", "Invited")

	// Ben can't log in before accepting the invitation.
	agent := e.browser()
	expect(t, agent.login("ben@minochat.test", "anything at all"), 422, "", "")

	token := e.outbox.token(t, "ben@minochat.test")
	link := "/reset-password?token=" + url.QueryEscape(token)
	expect(t, agent.get(link), 200, "", "Welcome, Ben Tan")
	expect(t, agent.post("/reset-password", "token", token, "password", "short", "confirm", "short"), 422, "", "at least 12")
	expect(t, agent.post("/reset-password", "token", token, "password", "bens passphrase", "confirm", "different one"), 422, "", "match")
	expect(t, agent.post("/reset-password", "token", token, "password", breachedPassword, "confirm", breachedPassword), 422, "", "data breach")
	expect(t, agent.post("/reset-password", "token", token, "password", "bens passphrase", "confirm", "bens passphrase"), 200, "/login", "")
	// The link works only once.
	expect(t, agent.get(link), 410, "", "work any more")

	expect(t, agent.login("ben@minochat.test", "bens passphrase"), 200, "/account/2fa/setup", "")
	benSecret, _ := agent.setup2FA("")
	expect(t, agent.get("/"), 200, "/inbox", "Inbox")

	// Agents can't see admin pages, or links to them.
	expect(t, agent.get("/users"), 403, "", "have access")
	expect(t, agent.get("/audit"), 403, "", "")
	expect(t, agent.get("/settings"), 403, "", "")
	if p := agent.get("/"); p.has(`href="/users"`) || p.has(`href="/settings"`) {
		t.Error("agent sees links to admin pages")
	}

	m := regexp.MustCompile(`/users/([0-9a-f-]{36})"[^>]*>Ben Tan`).FindStringSubmatch(admin.get("/users").body)
	if m == nil {
		t.Fatal("Ben not listed")
	}
	benURL := "/users/" + m[1]

	expect(t, admin.post(benURL, "name", "Ben Tan", "role", "supervisor"), 200, benURL, "Changes saved")
	expect(t, agent.get("/users"), 200, "/users", "Ben Tan") // supervisors can view
	expect(t, agent.get("/settings"), 403, "", "")           // but not change settings
	expect(t, agent.post(benURL, "name", "Ben", "role", "admin"), 403, "", "")

	// Disabling ends Ben's session at once.
	expect(t, admin.post(benURL+"/disable"), 200, benURL, "can no longer log in")
	expect(t, agent.get("/"), 200, "/login", "")
	expect(t, agent.login("ben@minochat.test", "bens passphrase"), 422, "", "")

	expect(t, admin.post(benURL+"/enable"), 200, benURL, "can log in again")
	expect(t, agent.fullLogin("ben@minochat.test", "bens passphrase", benSecret), 200, "/inbox", "")

	// Resetting Ben's two-step login logs him out; he must set it up again.
	expect(t, admin.post(benURL+"/reset-2fa"), 200, benURL, "Two-step login is off for Ben Tan")
	expect(t, agent.get("/"), 200, "/login", "")
	expect(t, agent.login("ben@minochat.test", "bens passphrase"), 200, "/account/2fa/setup", "")
}

func TestAdminGuards(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()

	var adminID string
	if err := e.pool.QueryRow(context.Background(), "SELECT id::text FROM users WHERE email = $1", adminEmail).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	self := "/users/" + adminID

	expect(t, admin.post(self+"/disable"), 200, self, "own account")
	expect(t, admin.post(self, "name", "Amina R", "role", "agent"), 422, "", "can&#39;t change your own role")
	expect(t, admin.get("/"), 200, "/inbox", "Inbox") // still an admin
	expect(t, admin.get("/users/not-a-uuid"), 404, "", "User not found")
}

func TestPasswordReset(t *testing.T) {
	e := newEnv(t)
	other, secret := e.newAdmin() // a session that should end when the password changes
	b := e.browser()

	expect(t, b.post("/forgot-password", "email", "nobody@minochat.test"), 200, "", "If an account uses")
	if e.outbox.count("nobody@minochat.test") != 0 {
		t.Fatal("emailed an address with no account")
	}

	expect(t, b.post("/forgot-password", "email", adminEmail), 200, "", "If an account uses")
	token := e.outbox.token(t, adminEmail)
	expect(t, b.get("/reset-password?token="+url.QueryEscape(token)), 200, "", "Choose a new password")
	expect(t, b.post("/reset-password", "token", token, "password", breachedPassword, "confirm", breachedPassword), 422, "", "data breach")
	expect(t, b.post("/reset-password", "token", token, "password", "a brand new passphrase", "confirm", "a brand new passphrase"), 200, "/login", "")

	expect(t, other.get("/"), 200, "/login", "") // logged out elsewhere
	expect(t, b.login(adminEmail, adminPassword), 422, "", "")
	// Two-step login is still required after a password reset.
	expect(t, b.fullLogin(adminEmail, "a brand new passphrase", secret), 200, "/inbox", "Inbox")
	expect(t, b.get("/reset-password?token=made-up"), 410, "", "")
}

func TestChangePassword(t *testing.T) {
	e := newEnv(t)
	b, secret := e.newAdmin()
	other := e.browser()
	expect(t, other.fullLogin(adminEmail, adminPassword, secret), 200, "/inbox", "")

	expect(t, b.post("/account/password", "current_password", "wrong one", "new_password", "another long passphrase", "confirm", "another long passphrase"),
		422, "", "isn&#39;t your current password")
	expect(t, b.post("/account/password", "current_password", adminPassword, "new_password", breachedPassword, "confirm", breachedPassword),
		422, "", "data breach")
	expect(t, b.post("/account/password", "current_password", adminPassword, "new_password", "another long passphrase", "confirm", "another long passphrase"),
		200, "/account", "Password changed")

	expect(t, b.get("/"), 200, "/inbox", "")     // this session continues
	expect(t, other.get("/"), 200, "/login", "") // the other one ended
	expect(t, other.fullLogin(adminEmail, "another long passphrase", secret), 200, "/inbox", "")
}

func TestTwoFactorCodes(t *testing.T) {
	e := newEnv(t)
	b, secret := e.newAdmin()

	c := e.browser()
	expect(t, c.login(adminEmail, adminPassword), 200, "/login/2fa", "Enter your code")
	expect(t, c.post("/login/2fa", "code", "123456"), 422, "", "didn&#39;t work")
	code := e.clock.nextCode(t, secret)
	expect(t, c.post("/login/2fa", "code", code), 200, "/inbox", "Inbox")

	// The same code can't be used twice.
	d := e.browser()
	expect(t, d.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, d.post("/login/2fa", "code", code), 422, "", "")

	// New recovery codes; each works once.
	codes := b.post("/account/recovery-codes")
	expect(t, codes, 200, "/account/recovery-codes", "Save your recovery codes")
	recovery := recoveryPattern.FindAllStringSubmatch(codes.body, -1)
	expect(t, b.get("/account/recovery-codes"), 200, "/account", "") // shown only once
	r1 := e.browser()
	expect(t, r1.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, r1.post("/login/2fa", "code", strings.ToUpper(recovery[0][1])), 200, "/inbox", "")
	r2 := e.browser()
	expect(t, r2.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, r2.post("/login/2fa", "code", recovery[0][1]), 422, "", "")
	expect(t, b.get("/account"), 200, "", ">9</span> unused recovery codes")

	// Moving to a new phone needs the password; afterwards only the new one works.
	setup := b.get("/account/2fa/setup")
	expect(t, setup, 200, "", "Move two-step login to a new phone")
	m := secretPattern.FindStringSubmatch(setup.body)
	newSecret := strings.ReplaceAll(m[1], " ", "")
	expect(t, b.post("/account/2fa/setup", "code", e.clock.nextCode(t, newSecret), "password", "wrong"), 422, "", "isn&#39;t your password")
	expect(t, b.post("/account/2fa/setup", "code", e.clock.nextCode(t, newSecret), "password", adminPassword), 200, "/account/recovery-codes", "")

	old := e.browser()
	expect(t, old.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, old.post("/login/2fa", "code", e.clock.nextCode(t, secret)), 422, "", "")
	expect(t, e.browser().fullLogin(adminEmail, adminPassword, newSecret), 200, "/inbox", "")
	expect(t, b.get("/audit"), 200, "", "Moved two-step login to a new app")
}

func TestSecondFactorExpires(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	expect(t, b.get("/login/2fa"), 200, "/login", "")
	expect(t, b.post("/login/2fa", "code", "123456"), 200, "/login", "took too long")
}

func TestDevices(t *testing.T) {
	e := newEnv(t)
	a, secret := e.newAdmin()
	b := e.browser()
	c := e.browser()
	expect(t, b.fullLogin(adminEmail, adminPassword, secret), 200, "/inbox", "")
	expect(t, c.fullLogin(adminEmail, adminPassword, secret), 200, "/inbox", "")

	acct := a.get("/account")
	expect(t, acct, 200, "", "Where you")
	if n := strings.Count(acct.body, `/revoke"`); n != 2 {
		t.Fatalf("want 2 other devices with a Log out button, got %d", n)
	}
	if !acct.has("This device") {
		t.Error("current device not marked")
	}

	// Log out one device.
	ids := regexp.MustCompile(`/account/sessions/([0-9a-f-]{36})/revoke`).FindAllStringSubmatch(acct.body, -1)
	expect(t, a.post("/account/sessions/"+ids[0][1]+"/revoke"), 200, "/account", "That device is logged out")
	loggedOut := 0
	for _, br := range []*browser{b, c} {
		if br.get("/").path == "/login" {
			loggedOut++
		}
	}
	if loggedOut != 1 {
		t.Fatalf("%d devices logged out, want 1", loggedOut)
	}

	// Log out every other device; this one stays.
	expect(t, a.post("/account/sessions/revoke-others"), 200, "/account", "logged out of all other devices")
	expect(t, b.get("/"), 200, "/login", "")
	expect(t, c.get("/"), 200, "/login", "")
	expect(t, a.get("/"), 200, "/inbox", "")

	// Logging out removes the device from the list.
	expect(t, b.fullLogin(adminEmail, adminPassword, secret), 200, "/inbox", "")
	expect(t, b.post("/logout"), 200, "/login", "")
	if n := strings.Count(a.get("/account").body, `/revoke"`); n != 0 {
		t.Errorf("logged-out device still listed (%d)", n)
	}
	expect(t, a.get("/audit"), 200, "", "Logged out all other devices")
}

func TestSettings(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()

	p := admin.get("/settings")
	expect(t, p, 200, "/settings", "Business hours")
	if !p.has(`value="Mino.AI"`) || !p.has(`value="10:00"`) || !p.has(`value="17:00"`) {
		t.Fatal("defaults missing: Mino.AI, 10:00-17:00")
	}

	weekdays := []string{"days", "1", "days", "2", "days", "3", "days", "4", "days", "5"}
	post := func(name, tz, open, close string, days ...string) page {
		return admin.post("/settings", append([]string{"name", name, "timezone", tz, "open", open, "close", close}, days...)...)
	}
	expect(t, post("", "Asia/Kuala_Lumpur", "10:00", "17:00", weekdays...), 422, "", "Enter a company name")
	expect(t, post("Mino.AI", "Mars/Olympus", "10:00", "17:00", weekdays...), 422, "", "Choose a time zone")
	expect(t, post("Mino.AI", "Asia/Kuala_Lumpur", "17:00", "10:00", weekdays...), 422, "", "after opening time")
	expect(t, post("Mino.AI", "Asia/Kuala_Lumpur", "10:00", "17:00"), 422, "", "at least one working day")

	expect(t, post("Mino.AI Sdn Bhd", "Asia/Singapore", "09:00", "18:00", append(weekdays, "days", "6")...),
		200, "/settings", "Settings saved")
	p = admin.get("/settings")
	if !p.has(`value="Mino.AI Sdn Bhd"`) || !p.has(`value="09:00"`) || !p.has(`<option value="Asia/Singapore" selected>`) {
		t.Error("settings not saved")
	}
	expect(t, admin.get("/audit"), 200, "", "Hours: Mon–Fri, 10:00–17:00 → Mon–Sat, 09:00–18:00")
}

func TestAuditLogPaging(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	ctx := context.Background()
	for i := range 60 {
		if _, err := e.pool.Exec(ctx, `INSERT INTO audit_logs (organization_id, action, metadata)
			SELECT organization_id, 'logout', '{}' FROM users WHERE email = $1`, adminEmail); err != nil {
			t.Fatal(i, err)
		}
	}
	p := admin.get("/audit")
	expect(t, p, 200, "", "Show older entries")
	m := regexp.MustCompile(`hx-get="(/audit\?before=\d+)"`).FindStringSubmatch(p.body)
	if m == nil {
		t.Fatal("no next-page link")
	}
	req, _ := http.NewRequest(http.MethodGet, e.url+m[1], nil)
	req.Header.Set("HX-Request", "true")
	more := admin.do(req)
	expect(t, more, 200, "", "<tr>")
	if more.has("<html") {
		t.Error("next page should be rows only")
	}
	if !more.has("First admin created") {
		t.Error("oldest entry missing from the last page")
	}
}

func TestTwoFactorRateLimit(t *testing.T) {
	e := newEnv(t)
	_, secret := e.newAdmin()
	// Successful logins don't use up the limit...
	for range 6 {
		expect(t, e.browser().fullLogin(adminEmail, adminPassword, secret), 200, "/inbox", "")
	}
	// ...but wrong codes do.
	b := e.browser()
	expect(t, b.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	for range 5 {
		expect(t, b.post("/login/2fa", "code", "000000"), 422, "", "")
	}
	expect(t, b.post("/login/2fa", "code", e.clock.nextCode(t, secret)), 429, "", "Too many attempts")
}
