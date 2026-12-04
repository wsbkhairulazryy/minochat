package auth

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"

	"github.com/wsbkhairulazryy/minochat/internal/store"
)

func TestPasswordHashAndCheck(t *testing.T) {
	h, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=19456,t=2,p=1$") {
		t.Errorf("unexpected hash format: %s", h)
	}

	ok, rehash, err := CheckPassword("correct horse battery staple", h)
	if err != nil || !ok || rehash {
		t.Errorf("right password: ok=%v rehash=%v err=%v", ok, rehash, err)
	}
	if ok, _, _ := CheckPassword("wrong password here", h); ok {
		t.Error("wrong password matched")
	}

	h2, _ := HashPassword("correct horse battery staple")
	if h == h2 {
		t.Error("two hashes of the same password should differ (random salt)")
	}
}

func TestPasswordNeedsRehash(t *testing.T) {
	old := "$argon2id$v=19$m=4096,t=1,p=1$c2FsdHNhbHRzYWx0c2FsdA$" +
		"tZmBVq0h3ZbFJ4p6XdN+5NqiaBDqYjgS0UvCZ8qGiNk"
	_, rehash, err := CheckPassword("anything", old)
	if err != nil || !rehash {
		t.Errorf("old settings: rehash=%v err=%v", rehash, err)
	}
}

func TestCheckPasswordRejectsGarbage(t *testing.T) {
	for _, h := range []string{"", "plain", "$argon2i$v=19$m=1,t=1,p=1$a$b", "$argon2id$v=19$m=x$a$b"} {
		if _, _, err := CheckPassword("x", h); err == nil {
			t.Errorf("CheckPassword(%q) should fail", h)
		}
	}
}

func TestValidatePassword(t *testing.T) {
	cases := map[string]bool{
		"short":                       false,
		"twelve chars":                true,
		"amina@example.com":           false, // same as email
		strings.Repeat("x", 129):      false,
		"a long passphrase is great!": true,
	}
	for pw, valid := range cases {
		if got := ValidatePassword(pw, "amina@example.com") == ""; got != valid {
			t.Errorf("ValidatePassword(%q) valid=%v, want %v", pw, got, valid)
		}
	}
}

func TestTokens(t *testing.T) {
	tok, hash := NewToken()
	if len(tok) < 40 {
		t.Errorf("token too short: %q", tok)
	}
	if !bytes.Equal(hash, HashToken(tok)) {
		t.Error("hash does not match token")
	}
	if other, _ := NewToken(); other == tok {
		t.Error("tokens should be random")
	}
}

func TestRecoveryCodes(t *testing.T) {
	code := NewRecoveryCode()
	if len(code) != 11 || code[5] != '-' {
		t.Fatalf("unexpected format: %q", code)
	}
	typed := strings.ToUpper(strings.Replace(code, "-", " ", 1))
	if !bytes.Equal(HashRecoveryCode(code), HashRecoveryCode(typed)) {
		t.Error("code should match regardless of case and separator")
	}
}

func TestMatchTOTP(t *testing.T) {
	enr, err := NewTOTPEnrollment("amina@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enr.QRDataURI, "data:image/png;base64,") {
		t.Error("QR code should be a PNG data URI")
	}

	now := time.Unix(1_800_000_000, 0)
	code, _ := totp.GenerateCodeCustom(enr.Secret, now, totpOpts)

	step, ok := MatchTOTP(enr.Secret, code, now)
	if !ok || step != now.Unix()/30 {
		t.Errorf("current code: ok=%v step=%d", ok, step)
	}
	if _, ok := MatchTOTP(enr.Secret, code, now.Add(30*time.Second)); !ok {
		t.Error("code from the previous step should still match (clock drift)")
	}
	if _, ok := MatchTOTP(enr.Secret, code, now.Add(2*time.Minute)); ok {
		t.Error("old code should not match")
	}
	if _, ok := MatchTOTP(enr.Secret, "12345", now); ok {
		t.Error("short code should not match")
	}
}

func TestPermissions(t *testing.T) {
	if !Can(store.UserRoleAdmin, PermUsersManage) {
		t.Error("admin should manage users")
	}
	if Can(store.UserRoleSupervisor, PermUsersManage) {
		t.Error("supervisor should not manage users")
	}
	if !Can(store.UserRoleSupervisor, PermAuditView) {
		t.Error("supervisor should see the audit log")
	}
	if Can(store.UserRoleAgent, PermUsersView) {
		t.Error("agent should not see users")
	}
}
