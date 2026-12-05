package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPrivacyTools(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	alwaysOpen(t, admin)
	ben, _ := e.invite(admin, "Ben Tan", "ben@mino.test", "agent")
	ctx := context.Background()

	// Settings → Privacy: admins only; https links only.
	expect(t, ben.get("/settings/privacy"), 403, "", "")
	expect(t, admin.post("/settings/privacy", "retention", "365", "privacy_url", "http://mino.ai/privacy"), 422, "", "full https:// address")
	expect(t, admin.post("/settings/privacy", "retention", "12", "privacy_url", ""), 422, "", "Choose one of the periods")
	expect(t, admin.post("/settings/privacy", "retention", "90", "privacy_url", "https://www.mino.ai/privacy"), 200, "/settings/privacy", "Privacy settings saved")
	v := e.visitor()
	if _, page := v.do(http.MethodGet, "/widget/"+company+"/chat", nil); !strings.Contains(page, `href="https://www.mino.ai/privacy"`) {
		t.Error("widget doesn't link the privacy notice")
	}

	// A customer with a conversation, an attachment and a ticket.
	v.send("My order is late, please help", "name", "Siti Aminah", "email", "siti@example.com")
	conv := firstConversation(t, admin, "unassigned")
	var contactID string
	if err := e.pool.QueryRow(ctx, "SELECT contact_id::text FROM conversations WHERE id = $1", conv).Scan(&contactID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `INSERT INTO messages (organization_id, conversation_id, sender, body, media_kind, media_key, media_filename)
		SELECT organization_id, id, 'contact', '', 'image', 'media/test-photo.jpg', 'photo.jpg' FROM conversations WHERE id = $1`, conv); err != nil {
		t.Fatal(err)
	}
	_ = e.files.Put(ctx, "media/test-photo.jpg", []byte("jpeg"), "image/jpeg")
	expect(t, admin.post("/inbox/"+conv+"/messages", "body", "Sorry Siti, checking now."), 204, "", "")
	expect(t, admin.post("/tickets", "subject", "Late order for Siti", "description", "Siti's order", "priority", "normal",
		"conversation", conv), 200, "/tickets/1001", "")
	expect(t, admin.post("/tickets/1001/comments", "body", "Siti called again."), 200, "", "")

	// Agents don't see the data tools.
	if ben.get("/contacts/" + contactID).has("Delete their data") {
		t.Error("an agent sees the delete button")
	}
	expect(t, ben.get("/contacts/"+contactID+"/export"), 403, "", "")

	// Access request: a JSON copy of everything about them.
	res, err := admin.client.Get(e.url + "/contacts/" + contactID + "/export")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var data struct {
		Contact       struct{ Name, Email string }
		Conversations []struct {
			Messages []struct{ From, Text, Attachment string }
		}
		Tickets []struct{ Subject string }
	}
	if err := json.Unmarshal(body, &data); err != nil {
		t.Fatalf("export: %v\n%s", err, body)
	}
	if data.Contact.Name != "Siti Aminah" || data.Contact.Email != "siti@example.com" || len(data.Conversations) != 1 ||
		len(data.Conversations[0].Messages) < 3 || len(data.Tickets) != 1 || !strings.Contains(res.Header.Get("Content-Disposition"), "customer-data-") {
		t.Errorf("export content:\n%s", body)
	}

	// Deletion request: needs DELETE typed; then everything personal goes.
	expect(t, admin.post("/contacts/"+contactID+"/delete", "confirm", "yes"), 200, "/contacts/"+contactID, "Nothing was deleted")
	expect(t, admin.post("/contacts/"+contactID+"/delete", "confirm", "DELETE"), 200, "/contacts", "1 conversations and 1 attachments")
	if e.files.Has("media/test-photo.jpg") {
		t.Error("attachment not deleted")
	}
	expect(t, admin.get("/contacts/"+contactID), 404, "", "")
	p := admin.get("/tickets/1001")
	if !p.has("Customer data deleted") || p.has("Siti") {
		t.Errorf("ticket after deletion:\n%s", p.body)
	}
	p = admin.get("/audit")
	if !p.has("Deleted a customer&#39;s data") || !p.has("Downloaded a customer&#39;s data") || p.has("Siti Aminah") {
		t.Errorf("audit log after deletion")
	}

	// Retention: closed conversations older than 90 days are deleted nightly.
	old := e.visitor()
	old.send("An old question")
	oldConv := firstConversation(t, admin, "unassigned")
	expect(t, admin.post("/inbox/"+oldConv+"/close", "view", "all"), 200, "", "")
	if _, err := e.pool.Exec(ctx, "UPDATE conversations SET last_message_at = now() - interval '100 days' WHERE id = $1", oldConv); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, "UPDATE contacts SET last_seen_at = now() - interval '100 days' WHERE id = (SELECT contact_id FROM conversations WHERE id = $1)", oldConv); err != nil {
		t.Fatal(err)
	}
	recent := e.visitor()
	recent.send("A recent question")
	if err := e.privacy.ApplyRetention(ctx); err != nil {
		t.Fatal(err)
	}
	if n := e.conversationCount(); n != 1 {
		t.Errorf("conversations after retention: %d, want 1", n)
	}
	expect(t, admin.get("/audit"), 200, "", "Deleted old data (retention period)")
}

func TestMonitoring(t *testing.T) {
	e := newEnv(t)
	admin, _ := e.newAdmin()
	ctx := context.Background()

	// Metrics need the token.
	res, _ := http.Get(e.url + "/metrics")
	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("/metrics without a token: %d", res.StatusCode)
	}
	res.Body.Close()
	admin.get("/inbox")
	req, _ := http.NewRequest(http.MethodGet, e.url+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+testMetricsToken)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	for _, want := range []string{`minochat_http_requests_total{code="2xx",method="GET",route="/inbox"}`, "minochat_backup_age_seconds -1", "minochat_jobs"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("metrics missing %q", want)
		}
	}

	// No backup yet: the status page says so, and admins are told once.
	expect(t, admin.get("/status"), 200, "", "None yet")
	if _, err := e.pool.Exec(ctx, "DELETE FROM system_alerts"); err != nil {
		t.Fatal(err)
	}
	mails := e.outbox.count(adminEmail)
	if err := e.watcher.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.watcher.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if e.outbox.count(adminEmail) != mails+1 {
		t.Errorf("backup alert emails: %d, want 1", e.outbox.count(adminEmail)-mails)
	}
	expect(t, admin.get("/notifications"), 200, "", "No successful database backup has been recorded yet.")

	// A backup is recorded by the backup job; the alert clears.
	if _, err := e.pool.Exec(ctx, "INSERT INTO backup_runs (ok, size_bytes, file) VALUES (true, 12400000, 'minochat-2026-12-05.dump')"); err != nil {
		t.Fatal(err)
	}
	if err := e.watcher.Check(ctx); err != nil {
		t.Fatal(err)
	}
	expect(t, admin.get("/status"), 200, "", "12.4 MB")
	var alerts int
	_ = e.pool.QueryRow(ctx, "SELECT count(*) FROM system_alerts WHERE kind = 'backup'").Scan(&alerts)
	if alerts != 0 {
		t.Error("backup alert not cleared")
	}
	// An old backup is stale again.
	if _, err := e.pool.Exec(ctx, "UPDATE backup_runs SET finished_at = now() - interval '30 hours'"); err != nil {
		t.Fatal(err)
	}
	h, err := e.watcher.Health(ctx)
	if err != nil || !h.BackupStale {
		t.Errorf("stale backup not noticed: %v %+v", err, h)
	}
	_ = time.Now
}
