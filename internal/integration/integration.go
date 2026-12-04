// Package integration stores connections to outside services (WhatsApp,
// later Gemini). Settings that aren't secret are stored as JSON; secrets
// are encrypted with APP_SECRET_KEY and never shown again in full.
package integration

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/platform/secretbox"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// ErrNotFound means there's no such integration in the organization.
var ErrNotFound = errors.New("integration: not found")

// Defaults for WhatsApp Cloud API. Check the current version in your Meta
// app dashboard; it can be changed per integration.
const (
	DefaultGraphBase    = "https://graph.facebook.com"
	DefaultGraphVersion = "v23.0"
)

// WhatsAppConfig is the non-secret part of a WhatsApp connection.
type WhatsAppConfig struct {
	PhoneNumberID string `json:"phone_number_id"`
	WABAID        string `json:"waba_id"`
	DisplayNumber string `json:"display_number"`
	APIBase       string `json:"api_base"`
	APIVersion    string `json:"api_version"`
}

// WhatsAppSecrets is the encrypted part.
type WhatsAppSecrets struct {
	AccessToken string `json:"access_token"`
	AppSecret   string `json:"app_secret"`
	VerifyToken string `json:"verify_token"`
}

// WhatsApp is a usable WhatsApp connection.
type WhatsApp struct {
	ID             uuid.UUID
	OrganizationID uuid.UUID
	Name           string
	Status         store.IntegrationStatus
	LastError      string
	Config         WhatsAppConfig
	Secrets        WhatsAppSecrets
}

// WhatsAppInput is what an admin types in. Empty secrets keep the saved ones.
type WhatsAppInput struct {
	Name        string
	Config      WhatsAppConfig
	AccessToken string
	AppSecret   string
}

// Service reads and writes integrations.
type Service struct {
	pool *pgxpool.Pool
	box  *secretbox.Box
}

// NewService creates a Service.
func NewService(pool *pgxpool.Pool, box *secretbox.Box) *Service {
	return &Service{pool: pool, box: box}
}

// List returns every integration in the organization.
func (s *Service) List(ctx context.Context, orgID uuid.UUID) ([]store.Integration, error) {
	return store.New(s.pool).ListIntegrations(ctx, orgID)
}

// WhatsAppByID loads and decrypts a WhatsApp connection. orgID may be
// uuid.Nil for webhooks, which don't know the organization yet.
func (s *Service) WhatsAppByID(ctx context.Context, orgID, id uuid.UUID) (WhatsApp, error) {
	q := store.New(s.pool)
	var row store.Integration
	var err error
	if orgID == uuid.Nil {
		row, err = q.GetIntegrationByID(ctx, id)
	} else {
		row, err = q.GetIntegration(ctx, store.GetIntegrationParams{ID: id, OrganizationID: orgID})
	}
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.Kind != store.IntegrationKindWhatsapp) {
		return WhatsApp{}, ErrNotFound
	}
	if err != nil {
		return WhatsApp{}, err
	}
	return s.decode(row)
}

func (s *Service) decode(row store.Integration) (WhatsApp, error) {
	w := WhatsApp{ID: row.ID, OrganizationID: row.OrganizationID, Name: row.Name, Status: row.Status, LastError: row.LastError}
	if err := json.Unmarshal(row.Config, &w.Config); err != nil {
		return w, err
	}
	if len(row.SecretsEnc) > 0 {
		plain, err := s.box.Open(row.SecretsEnc)
		if err != nil {
			return w, errors.New("integration: can't decrypt secrets (was APP_SECRET_KEY changed?)")
		}
		if err := json.Unmarshal(plain, &w.Secrets); err != nil {
			return w, err
		}
	}
	if w.Config.APIBase == "" {
		w.Config.APIBase = DefaultGraphBase
	}
	if w.Config.APIVersion == "" {
		w.Config.APIVersion = DefaultGraphVersion
	}
	return w, nil
}

var (
	digits       = regexp.MustCompile(`^[0-9]{5,30}$`)
	graphVersion = regexp.MustCompile(`^v[0-9]{1,3}\.[0-9]$`)
)

func validate(in WhatsAppInput, creating bool) error {
	switch {
	case strings.TrimSpace(in.Name) == "" || len([]rune(in.Name)) > 100:
		return &auth.FieldError{Field: "name", Message: "Give this connection a name of up to 100 characters."}
	case !digits.MatchString(in.Config.PhoneNumberID):
		return &auth.FieldError{Field: "phone_number_id", Message: "Copy the Phone number ID from WhatsApp → API Setup in your Meta app. It's a long number."}
	case !digits.MatchString(in.Config.WABAID):
		return &auth.FieldError{Field: "waba_id", Message: "Copy the WhatsApp Business Account ID from the same page. It's a long number."}
	case in.Config.APIVersion != "" && !graphVersion.MatchString(in.Config.APIVersion):
		return &auth.FieldError{Field: "api_version", Message: "Use a version like v23.0."}
	case creating && in.AccessToken == "":
		return &auth.FieldError{Field: "access_token", Message: "Paste the access token."}
	case creating && in.AppSecret == "":
		return &auth.FieldError{Field: "app_secret", Message: "Paste the App secret from App settings → Basic."}
	}
	if in.Config.APIBase != "" && !strings.HasPrefix(in.Config.APIBase, "https://") && !strings.HasPrefix(in.Config.APIBase, "http://") {
		return &auth.FieldError{Field: "api_base", Message: "Use an address starting with https://."}
	}
	return nil
}

// newVerifyToken makes the token Meta echoes back when the webhook is set up.
func newVerifyToken() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// SaveWhatsApp creates a connection (id == uuid.Nil) or updates one.
func (s *Service) SaveWhatsApp(ctx context.Context, actor store.User, id uuid.UUID, in WhatsAppInput) (WhatsApp, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.AccessToken = strings.TrimSpace(in.AccessToken)
	in.AppSecret = strings.TrimSpace(in.AppSecret)
	in.Config.PhoneNumberID = strings.TrimSpace(in.Config.PhoneNumberID)
	in.Config.WABAID = strings.TrimSpace(in.Config.WABAID)
	in.Config.APIVersion = strings.TrimSpace(in.Config.APIVersion)
	in.Config.APIBase = strings.TrimRight(strings.TrimSpace(in.Config.APIBase), "/")
	creating := id == uuid.Nil
	if err := validate(in, creating); err != nil {
		return WhatsApp{}, err
	}

	secrets := WhatsAppSecrets{AccessToken: in.AccessToken, AppSecret: in.AppSecret, VerifyToken: newVerifyToken()}
	if !creating {
		cur, err := s.WhatsAppByID(ctx, actor.OrganizationID, id)
		if err != nil {
			return WhatsApp{}, err
		}
		secrets.VerifyToken = cur.Secrets.VerifyToken
		if secrets.AccessToken == "" {
			secrets.AccessToken = cur.Secrets.AccessToken
		}
		if secrets.AppSecret == "" {
			secrets.AppSecret = cur.Secrets.AppSecret
		}
		if in.Config.DisplayNumber == "" {
			in.Config.DisplayNumber = cur.Config.DisplayNumber
		}
	}
	cfg, _ := json.Marshal(in.Config)
	plain, _ := json.Marshal(secrets)
	sealed := s.box.Seal(plain)

	var row store.Integration
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		action := "integration.created"
		if creating {
			row, err = q.CreateIntegration(ctx, store.CreateIntegrationParams{
				OrganizationID: actor.OrganizationID, Kind: store.IntegrationKindWhatsapp,
				Name: in.Name, Config: cfg, SecretsEnc: sealed,
			})
		} else {
			action = "integration.updated"
			row, err = q.UpdateIntegration(ctx, store.UpdateIntegrationParams{ID: id, Name: in.Name, Config: cfg, SecretsEnc: sealed})
		}
		if err != nil {
			return err
		}
		// Record which secrets changed, never their values.
		meta := map[string]any{"kind": "whatsapp", "name": in.Name}
		var changed []string
		if in.AccessToken != "" {
			changed = append(changed, "access token")
		}
		if in.AppSecret != "" {
			changed = append(changed, "app secret")
		}
		if len(changed) > 0 {
			meta["secrets_changed"] = strings.Join(changed, ", ")
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: action,
			TargetType: "integration", TargetID: row.ID.String(), Meta: meta,
		})
	})
	if err != nil {
		return WhatsApp{}, err
	}
	return s.decode(row)
}

// SetStatus records the result of a connection check, or enables/disables.
func (s *Service) SetStatus(ctx context.Context, id uuid.UUID, status store.IntegrationStatus, lastError string) error {
	return store.New(s.pool).SetIntegrationStatus(ctx, store.SetIntegrationStatusParams{ID: id, Status: status, LastError: lastError})
}

// Mask shows only the end of a secret: "••••••••3f9a".
func Mask(secret string) string {
	if secret == "" {
		return ""
	}
	if len(secret) <= 8 {
		return "••••••••"
	}
	return "••••••••" + secret[len(secret)-4:]
}

// ---- Gemini ------------------------------------------------------------------

// GeminiConfig is the non-secret part of the Gemini connection.
type GeminiConfig struct {
	ChatModel  string `json:"chat_model"`
	EmbedModel string `json:"embed_model"`
	APIBase    string `json:"api_base,omitempty"` // tests only
}

// Gemini is a usable Gemini connection.
type Gemini struct {
	ID        uuid.UUID
	Status    store.IntegrationStatus
	LastError string
	Config    GeminiConfig
	APIKey    string
}

// GeminiFor returns the organization's Gemini connection.
func (s *Service) GeminiFor(ctx context.Context, orgID uuid.UUID) (Gemini, error) {
	row, err := store.New(s.pool).GetGeminiIntegration(ctx, orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Gemini{}, ErrNotFound
	}
	if err != nil {
		return Gemini{}, err
	}
	g := Gemini{ID: row.ID, Status: row.Status, LastError: row.LastError}
	if err := json.Unmarshal(row.Config, &g.Config); err != nil {
		return g, err
	}
	if len(row.SecretsEnc) > 0 {
		plain, err := s.box.Open(row.SecretsEnc)
		if err != nil {
			return g, errors.New("integration: can't decrypt the Gemini key (was APP_SECRET_KEY changed?)")
		}
		var sec struct {
			APIKey string `json:"api_key"`
		}
		if err := json.Unmarshal(plain, &sec); err != nil {
			return g, err
		}
		g.APIKey = sec.APIKey
	}
	return g, nil
}

var modelName = regexp.MustCompile(`^[a-z0-9][a-z0-9.\-]{2,60}$`)

// SaveGemini creates or updates the Gemini connection. An empty key keeps
// the saved one.
func (s *Service) SaveGemini(ctx context.Context, actor store.User, cfg GeminiConfig, apiKey string) (Gemini, error) {
	apiKey = strings.TrimSpace(apiKey)
	cfg.ChatModel, cfg.EmbedModel = strings.TrimSpace(cfg.ChatModel), strings.TrimSpace(cfg.EmbedModel)
	if !modelName.MatchString(cfg.ChatModel) {
		return Gemini{}, &auth.FieldError{Field: "chat_model", Message: "Use a model name like gemini-3.5-flash-lite."}
	}
	if !modelName.MatchString(cfg.EmbedModel) {
		return Gemini{}, &auth.FieldError{Field: "embed_model", Message: "Use a model name like gemini-embedding-001."}
	}
	cur, err := s.GeminiFor(ctx, actor.OrganizationID)
	creating := errors.Is(err, ErrNotFound)
	if err != nil && !creating {
		return Gemini{}, err
	}
	if apiKey == "" {
		if creating {
			return Gemini{}, &auth.FieldError{Field: "api_key", Message: "Paste your Gemini API key from aistudio.google.com/apikey."}
		}
		apiKey = cur.APIKey
	}
	if cfg.APIBase == "" {
		cfg.APIBase = cur.Config.APIBase
	}
	conf, _ := json.Marshal(cfg)
	plain, _ := json.Marshal(map[string]string{"api_key": apiKey})
	sealed := s.box.Seal(plain)
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var row store.Integration
		var err error
		action := "integration.created"
		if creating {
			row, err = q.CreateIntegration(ctx, store.CreateIntegrationParams{
				OrganizationID: actor.OrganizationID, Kind: store.IntegrationKindGemini, Name: "Google Gemini",
				Config: conf, SecretsEnc: sealed,
			})
		} else {
			action = "integration.updated"
			row, err = q.UpdateIntegration(ctx, store.UpdateIntegrationParams{ID: cur.ID, Name: "Google Gemini", Config: conf, SecretsEnc: sealed})
		}
		if err != nil {
			return err
		}
		meta := map[string]any{"kind": "gemini", "name": "Google Gemini", "models": cfg.ChatModel + ", " + cfg.EmbedModel}
		if apiKey != cur.APIKey {
			meta["secrets_changed"] = "API key"
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: actor.OrganizationID, ActorID: &actor.ID, Action: action,
			TargetType: "integration", TargetID: row.ID.String(), Meta: meta,
		})
	})
	if err != nil {
		return Gemini{}, err
	}
	return s.GeminiFor(ctx, actor.OrganizationID)
}
