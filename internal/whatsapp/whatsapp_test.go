package whatsapp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSignature(t *testing.T) {
	body := []byte(`{"object":"whatsapp_business_account"}`)
	sig := Sign("s3cret", body)
	if !VerifySignature("s3cret", body, sig) {
		t.Fatal("valid signature rejected")
	}
	for _, bad := range []struct{ secret, header string }{
		{"other", sig},
		{"s3cret", "sha256=00"},
		{"s3cret", strings.TrimPrefix(sig, "sha256=")},
		{"s3cret", ""},
		{"", sig},
	} {
		if VerifySignature(bad.secret, body, bad.header) {
			t.Errorf("accepted %q with secret %q", bad.header, bad.secret)
		}
	}
	if VerifySignature("s3cret", append(body, ' '), sig) {
		t.Error("accepted a changed body")
	}
}

// A real webhook from Meta's documentation, with the message types we handle.
const sample = `{
  "object": "whatsapp_business_account",
  "entry": [{"id": "102290129340398", "changes": [{"field": "messages", "value": {
    "messaging_product": "whatsapp",
    "metadata": {"display_phone_number": "15550783881", "phone_number_id": "106540352242922"},
    "contacts": [{"profile": {"name": "Sheena Nelson"}, "wa_id": "16505551234"}],
    "messages": [
      {"from": "16505551234", "id": "wamid.1", "timestamp": "1749416383", "type": "text", "text": {"body": "Does it come in another color?"}},
      {"from": "16505551234", "id": "wamid.2", "timestamp": "1749416384", "type": "image", "image": {"caption": "This one", "mime_type": "image/jpeg", "sha256": "x", "id": "1003383421387256"}},
      {"from": "16505551234", "id": "wamid.3", "timestamp": "1749416385", "type": "location", "location": {"latitude": 3.139, "longitude": 101.6869, "name": "KLCC", "address": "Kuala Lumpur"}},
      {"from": "16505551234", "id": "wamid.4", "timestamp": "1749416386", "type": "interactive", "interactive": {"type": "button_reply", "button_reply": {"id": "b1", "title": "Talk to a person"}}},
      {"from": "16505551234", "id": "wamid.5", "timestamp": "1749416387", "type": "reaction", "reaction": {"message_id": "wamid.x", "emoji": "👍"}},
      {"from": "16505551234", "id": "wamid.6", "timestamp": "1749416388", "type": "unsupported"}
    ]
  }}]}]
}`

func TestReadMessages(t *testing.T) {
	var p Payload
	if err := json.Unmarshal([]byte(sample), &p); err != nil {
		t.Fatal(err)
	}
	v := p.Entry[0].Changes[0].Value
	if v.Metadata.PhoneNumberID != "106540352242922" || v.Contacts[0].Profile.Name != "Sheena Nelson" {
		t.Fatal("metadata not parsed")
	}
	want := []struct {
		body, kind string
		ok         bool
	}{
		{"Does it come in another color?", "", true},
		{"This one", "image", true},
		{"📍 KLCC, Kuala Lumpur\nhttps://maps.google.com/?q=3.139000,101.686900", "", true},
		{"Talk to a person", "", true},
		{"", "", false},
		{"[A unsupported message type", "", true},
	}
	for i, m := range v.Messages {
		in, ok := m.Read()
		if ok != want[i].ok || in.MediaKind != want[i].kind || !strings.HasPrefix(in.Body, strings.TrimSuffix(want[i].body, " type")) {
			t.Errorf("message %d: got %+v ok=%v", i, in, ok)
		}
	}
	if in, _ := v.Messages[1].Read(); in.Media.ID != "1003383421387256" || in.Media.MimeType != "image/jpeg" {
		t.Error("image media not read")
	}
}

func TestClient(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":{"message":"Invalid OAuth access token.","code":190}}`)
			return
		}
		switch {
		case r.Method == "POST" && r.URL.Path == "/v23.0/111/messages":
			_ = json.NewDecoder(r.Body).Decode(&got)
			if got["to"] == "60100000000" {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":{"message":"(#131047) Re-engagement message","code":131047,"error_data":{"details":"More than 24 hours have passed since the recipient last replied"}}}`)
				return
			}
			_, _ = io.WriteString(w, `{"messaging_product":"whatsapp","contacts":[{"input":"60123","wa_id":"60123"}],"messages":[{"id":"wamid.OUT"}]}`)
		case r.URL.Path == "/v23.0/222/message_templates":
			_, _ = io.WriteString(w, `{"data":[
				{"name":"order_update","language":"en","status":"APPROVED","category":"UTILITY","components":[{"type":"BODY","text":"Hi {{1}}, order {{2}} is ready."}]},
				{"name":"draft","language":"en","status":"PENDING","components":[]}]}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	c := Client{Base: srv.URL, Version: "v23.0", PhoneNumberID: "111", WABAID: "222", Token: "tok"}
	ctx := context.Background()

	id, err := c.SendText(ctx, "60123", "Hello")
	if err != nil || id != "wamid.OUT" || got["type"] != "text" || got["messaging_product"] != "whatsapp" {
		t.Fatalf("SendText: %q %v %v", id, err, got)
	}
	if _, err := c.SendTemplate(ctx, "60123", TemplateSend{Name: "order_update", Language: "en", Params: []string{"Siti", "#1042"}}); err != nil {
		t.Fatal(err)
	}
	tpl := got["template"].(map[string]any)
	if tpl["name"] != "order_update" || !strings.Contains(mustJSON(tpl), `"text":"#1042"`) {
		t.Errorf("template payload: %s", mustJSON(tpl))
	}

	_, err = c.SendText(ctx, "60100000000", "late")
	var api *APIError
	if !errorsAs(err, &api) || api.Code != 131047 || IsTemporary(err) || !strings.Contains(err.Error(), "24 hours") {
		t.Errorf("window error: %v", err)
	}

	bad := c
	bad.Token = "wrong"
	if _, err := bad.SendText(ctx, "60123", "x"); err == nil || !strings.Contains(err.Error(), "190") {
		t.Errorf("bad token: %v", err)
	}

	tpls, err := c.ListTemplates(ctx)
	if err != nil || len(tpls) != 1 || tpls[0].Params != 2 {
		t.Fatalf("templates: %+v %v", tpls, err)
	}
	if got := FillTemplate(tpls[0].Body, []string{"Siti", "#1042"}); got != "Hi Siti, order #1042 is ready." {
		t.Errorf("FillTemplate = %q", got)
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func errorsAs(err error, target **APIError) bool {
	e, ok := err.(*APIError)
	if ok {
		*target = e
	}
	return ok
}
