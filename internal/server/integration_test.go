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
	"fmt"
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

	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/platform/database"
	"github.com/wsbkhairulazryy/minochat/internal/platform/mail"
	"github.com/wsbkhairulazryy/minochat/internal/platform/ratelimit"
	"github.com/wsbkhairulazryy/minochat/internal/platform/secretbox"
	"github.com/wsbkhairulazryy/minochat/internal/store"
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

// linkFor returns the path of the newest link emailed to the address.
func (o *fakeOutbox) linkFor(t *testing.T, to string) string {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := len(o.msgs) - 1; i >= 0; i-- {
		if o.msgs[i].To == to {
			u, err := url.Parse(linkPattern.FindString(o.msgs[i].Text))
			if err != nil {
				t.Fatal(err)
			}
			return u.RequestURI()
		}
	}
	t.Fatalf("no email to %s", to)
	return ""
}

type env struct {
	t      *testing.T
	url    string
	pool   *pgxpool.Pool
	outbox *fakeOutbox
	auth   *auth.Service
}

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
	authSvc := auth.NewService(auth.Deps{
		Pool: pool, Box: box, Limiter: ratelimit.NewMemory(), Outbox: outbox,
		BaseURL: "http://minochat.test", Log: log,
	})
	srv := New(Deps{
		Log: log, Version: "test",
		Sessions: NewSessionManager(pool, false),
		Queries:  store.New(pool),
		Auth:     authSvc,
		Users:    user.NewService(pool, authSvc),
	})
	ts := httptest.NewServer(srv.Routes())

	t.Cleanup(func() {
		ts.Close()
		pool.Close()
		_, _ = admin.Exec(ctx, "DROP DATABASE "+dbName+" WITH (FORCE)")
		_ = admin.Close(ctx)
	})
	return &env{t: t, url: ts.URL, pool: pool, outbox: outbox, auth: authSvc}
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
		form.Set(fields[i], fields[i+1])
	}
	req, _ := http.NewRequest(http.MethodPost, b.env.url+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req)
}

func (b *browser) login(email, password string) page {
	b.t.Helper()
	return b.post("/login", "email", email, "password", password)
}

func expect(t *testing.T, p page, status int, path, text string) {
	t.Helper()
	if p.status != status || (path != "" && p.path != path) || (text != "" && !p.has(text)) {
		snippet := p.body
		if len(snippet) > 600 {
			snippet = snippet[:600]
		}
		t.Fatalf("got status %d at %s, want %d at %s containing %q\n%s", p.status, p.path, status, path, text, snippet)
	}
}

const adminEmail = "amina@minochat.test"
const adminPassword = "a long admin passphrase"

// newAdmin creates the first admin through the bootstrap link, like
// `app create-admin` followed by opening the link.
func (e *env) newAdmin() *browser {
	e.t.Helper()
	link, err := e.auth.CreateAdmin(context.Background(), "MinoChat Sdn Bhd", "Amina Rahman", adminEmail)
	if err != nil {
		e.t.Fatal(err)
	}
	u, _ := url.Parse(link)
	b := e.browser()
	expect(e.t, b.get(u.RequestURI()), 200, "", "Set your password")
	token := u.Query().Get("token")
	expect(e.t, b.post("/reset-password", "token", token, "password", adminPassword, "confirm", adminPassword),
		200, "/login", "Your password is set")
	expect(e.t, b.login(adminEmail, adminPassword), 200, "/", "Hello, Amina")
	return b
}

func TestLoginLogout(t *testing.T) {
	e := newEnv(t)
	b := e.browser()

	expect(t, b.get("/"), 200, "/login", "Log in to MinoChat")
	expect(t, b.get("/users"), 200, "/login", "")

	admin := e.newAdmin()

	expect(t, b.login(adminEmail, "wrong password!!"), 422, "/login", "don&#39;t match")
	expect(t, b.login("nobody@minochat.test", "whatever password"), 422, "/login", "don&#39;t match")

	// Logging in returns to the page that was asked for.
	expect(t, b.post("/login", "email", adminEmail, "password", adminPassword, "next", "/users"), 200, "/users", "Amina Rahman")
	expect(t, b.post("/login", "email", adminEmail, "password", adminPassword, "next", "https://evil.example"), 200, "/", "")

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

func TestInviteRolesAndDisable(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin()

	// Validation errors are shown on the form.
	expect(t, admin.post("/users", "name", "", "email", "not-an-email", "role", "agent"), 422, "", "Enter a name")
	expect(t, admin.post("/users", "name", "Dup", "email", adminEmail, "role", "agent"), 422, "", "already has an account")

	expect(t, admin.post("/users", "name", "Ben Tan", "email", "Ben@MinoChat.test", "role", "agent"),
		200, "/users", "Invitation sent to ben@minochat.test")
	expect(t, admin.get("/users"), 200, "", "Invited")

	// Ben can't log in before accepting the invitation.
	agent := e.browser()
	expect(t, agent.login("ben@minochat.test", "anything at all"), 422, "", "")

	link := e.outbox.linkFor(t, "ben@minochat.test")
	expect(t, agent.get(link), 200, "", "Welcome, Ben Tan")
	token := strings.TrimPrefix(link, "/reset-password?token=")
	token, _ = url.QueryUnescape(token)
	expect(t, agent.post("/reset-password", "token", token, "password", "short", "confirm", "short"), 422, "", "at least 12")
	expect(t, agent.post("/reset-password", "token", token, "password", "bens passphrase", "confirm", "different one"), 422, "", "match")
	expect(t, agent.post("/reset-password", "token", token, "password", "bens passphrase", "confirm", "bens passphrase"), 200, "/login", "")
	// The link works only once.
	expect(t, agent.get(link), 410, "", "work any more")

	expect(t, agent.login("ben@minochat.test", "bens passphrase"), 200, "/", "Hello, Ben")

	// Agents can't see admin pages, or links to them.
	expect(t, agent.get("/users"), 403, "", "have access")
	expect(t, agent.get("/audit"), 403, "", "")
	if p := agent.get("/"); p.has(`href="/users"`) {
		t.Error("agent sees a link to Users")
	}

	// Find Ben's ID from the users page.
	m := regexp.MustCompile(`/users/([0-9a-f-]{36})"[^>]*>Ben Tan`).FindStringSubmatch(admin.get("/users").body)
	if m == nil {
		t.Fatal("Ben not listed")
	}
	benURL := "/users/" + m[1]

	expect(t, admin.post(benURL, "name", "Ben Tan", "role", "supervisor"), 200, benURL, "Changes saved")
	expect(t, agent.get("/users"), 200, "/users", "Ben Tan") // supervisors can view
	expect(t, agent.post(benURL, "name", "Ben", "role", "admin"), 403, "", "")

	// Disabling ends Ben's session at once.
	expect(t, admin.post(benURL+"/disable"), 200, benURL, "can no longer log in")
	expect(t, agent.get("/"), 200, "/login", "")
	expect(t, agent.login("ben@minochat.test", "bens passphrase"), 422, "", "")

	expect(t, admin.post(benURL+"/enable"), 200, benURL, "can log in again")
	expect(t, agent.login("ben@minochat.test", "bens passphrase"), 200, "/", "")
}

func TestAdminGuards(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin()

	var adminID string
	if err := e.pool.QueryRow(context.Background(), "SELECT id::text FROM users WHERE email = $1", adminEmail).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	self := "/users/" + adminID

	expect(t, admin.post(self+"/disable"), 200, self, "own account")
	// The role field is ignored for yourself; the name still saves.
	expect(t, admin.post(self, "name", "Amina R", "role", "agent"), 422, "", "can&#39;t change your own role")
	expect(t, admin.get("/"), 200, "/", "Hello, Amina") // still an admin
	expect(t, admin.get("/users/not-a-uuid"), 404, "", "User not found")
}

func TestPasswordReset(t *testing.T) {
	e := newEnv(t)
	other := e.newAdmin() // a session that should end when the password changes
	b := e.browser()

	expect(t, b.post("/forgot-password", "email", "nobody@minochat.test"), 200, "", "If an account uses")
	if e.outbox.count("nobody@minochat.test") != 0 {
		t.Fatal("emailed an address with no account")
	}

	expect(t, b.post("/forgot-password", "email", adminEmail), 200, "", "If an account uses")
	link := e.outbox.linkFor(t, adminEmail)
	expect(t, b.get(link), 200, "", "Choose a new password")
	token, _ := url.QueryUnescape(strings.TrimPrefix(link, "/reset-password?token="))
	expect(t, b.post("/reset-password", "token", token, "password", "a brand new passphrase", "confirm", "a brand new passphrase"), 200, "/login", "")

	expect(t, other.get("/"), 200, "/login", "") // logged out elsewhere
	expect(t, b.login(adminEmail, adminPassword), 422, "", "")
	expect(t, b.login(adminEmail, "a brand new passphrase"), 200, "/", "Hello, Amina")
	expect(t, b.get("/reset-password?token=made-up"), 410, "", "")
}

func TestChangePassword(t *testing.T) {
	e := newEnv(t)
	b := e.newAdmin()
	other := e.browser()
	expect(t, other.login(adminEmail, adminPassword), 200, "/", "")

	expect(t, b.post("/account/password", "current_password", "wrong one", "new_password", "another long passphrase", "confirm", "another long passphrase"),
		422, "", "isn&#39;t your current password")
	expect(t, b.post("/account/password", "current_password", adminPassword, "new_password", "another long passphrase", "confirm", "another long passphrase"),
		200, "/account", "Password changed")

	expect(t, b.get("/"), 200, "/", "Hello")     // this session continues
	expect(t, other.get("/"), 200, "/login", "") // the other one ended
	expect(t, other.login(adminEmail, "another long passphrase"), 200, "/", "")
}

var secretPattern = regexp.MustCompile(`select-all break-all font-mono text-body-sm">([A-Z2-7 ]+)<`)

func TestTwoFactor(t *testing.T) {
	e := newEnv(t)
	b := e.newAdmin()

	setup := b.get("/account/2fa/setup")
	expect(t, setup, 200, "", "Scan this code")
	m := secretPattern.FindStringSubmatch(setup.body)
	if m == nil {
		t.Fatal("secret not shown")
	}
	secret := strings.ReplaceAll(m[1], " ", "")
	code := func(at time.Time) string {
		c, err := totp.GenerateCodeCustom(secret, at, totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	expect(t, b.post("/account/2fa/setup", "code", "000000"), 422, "", "didn&#39;t work")
	codes := b.post("/account/2fa/setup", "code", code(time.Now()))
	expect(t, codes, 200, "/account/recovery-codes", "Save your recovery codes")
	recovery := regexp.MustCompile(`<li class="select-all">([a-z0-9]{5}-[a-z0-9]{5})</li>`).FindAllStringSubmatch(codes.body, -1)
	if len(recovery) != 10 {
		t.Fatalf("got %d recovery codes, want 10", len(recovery))
	}
	// Shown only once.
	expect(t, b.get("/account/recovery-codes"), 200, "/account", "unused recovery codes")

	// Logging in now asks for a code.
	c := e.browser()
	expect(t, c.login(adminEmail, adminPassword), 200, "/login/2fa", "Enter your code")
	expect(t, c.get("/"), 200, "/login", "") // not logged in yet
	expect(t, c.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, c.post("/login/2fa", "code", "123456"), 422, "", "didn&#39;t work")
	// The code used during setup can't be used again; the next one can.
	expect(t, c.post("/login/2fa", "code", code(time.Now().Add(30*time.Second))), 200, "/", "Hello, Amina")

	// A recovery code works once.
	d := e.browser()
	expect(t, d.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, d.post("/login/2fa", "code", strings.ToUpper(recovery[0][1])), 200, "/", "Hello")
	d2 := e.browser()
	expect(t, d2.login(adminEmail, adminPassword), 200, "/login/2fa", "")
	expect(t, d2.post("/login/2fa", "code", recovery[0][1]), 422, "", "")
	expect(t, b.get("/account"), 200, "", ">9</span> unused recovery codes")

	// Turning it off needs the password.
	expect(t, b.post("/account/2fa/disable", "password", "wrong"), 422, "", "isn&#39;t your password")
	expect(t, b.post("/account/2fa/disable", "password", adminPassword), 200, "/account", "Two-step login is off")
	expect(t, c.get("/"), 200, "/login", "") // other sessions ended
	expect(t, e.browser().login(adminEmail, adminPassword), 200, "/", "Hello")
}

func TestSecondFactorExpires(t *testing.T) {
	e := newEnv(t)
	b := e.browser()
	expect(t, b.get("/login/2fa"), 200, "/login", "")
	expect(t, b.post("/login/2fa", "code", "123456"), 200, "/login", "took too long")
}

func TestAuditLogPaging(t *testing.T) {
	e := newEnv(t)
	admin := e.newAdmin()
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
	_ = fmt.Sprint()
}
