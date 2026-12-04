package auth

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// BreachChecker reports whether a password appears in known data breaches.
type BreachChecker interface {
	Breached(ctx context.Context, password string) (bool, error)
}

// PwnedPasswords checks the Have I Been Pwned password list. Only the first
// 5 characters of the password's SHA-1 hash leave the server (k-anonymity);
// the service never sees the password or its full hash.
type PwnedPasswords struct {
	BaseURL string // defaults to https://api.pwnedpasswords.com
	Client  *http.Client
}

// Breached implements BreachChecker.
func (p PwnedPasswords) Breached(ctx context.Context, password string) (bool, error) {
	sum := sha1.Sum([]byte(password))
	hash := strings.ToUpper(hex.EncodeToString(sum[:]))
	prefix, suffix := hash[:5], hash[5:]

	base := p.BaseURL
	if base == "" {
		base = "https://api.pwnedpasswords.com"
	}
	client := p.Client
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/range/"+prefix, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Add-Padding", "true") // hides how many matches the prefix has
	req.Header.Set("User-Agent", "MinoChat")
	res, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false, fmt.Errorf("pwned passwords: status %d", res.StatusCode)
	}

	sc := bufio.NewScanner(res.Body)
	for sc.Scan() {
		line := sc.Text()
		hashSuffix, count, ok := strings.Cut(line, ":")
		if ok && hashSuffix == suffix && strings.TrimSpace(count) != "0" {
			return true, nil
		}
	}
	return false, sc.Err()
}
