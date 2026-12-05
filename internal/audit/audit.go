// Package audit records who did what, for the audit log.
package audit

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// Actions recorded in the audit log.
const (
	LoginSucceeded       = "login.succeeded"
	LoginFailed          = "login.failed"
	Logout               = "logout"
	PasswordResetRequest = "password.reset_requested"
	PasswordSet          = "password.set"
	PasswordChanged      = "password.changed"
	TwoFactorEnabled     = "2fa.enabled"
	TwoFactorDisabled    = "2fa.disabled" // no longer possible; kept for old entries
	TwoFactorChanged     = "2fa.changed"
	RecoveryCodesRenewed = "2fa.recovery_codes_renewed"
	RecoveryCodeUsed     = "2fa.recovery_code_used"
	UserInvited          = "user.invited"
	UserInviteResent     = "user.invite_resent"
	UserUpdated          = "user.updated"
	UserDisabled         = "user.disabled"
	UserEnabled          = "user.enabled"
	UserTwoFactorReset   = "user.2fa_reset"
	AdminBootstrapped    = "user.admin_created"
	SessionRevoked       = "session.revoked"
	SessionsRevoked      = "session.revoked_others"
	SettingsUpdated      = "settings.updated"
	IntegrationCreated   = "integration.created"
	IntegrationUpdated   = "integration.updated"
	IntegrationEnabled   = "integration.enabled"
	IntegrationDisabled  = "integration.disabled"
	KnowledgeAdded       = "knowledge.added"
	KnowledgeDeleted     = "knowledge.deleted"
	AISettingsUpdated    = "ai.settings_updated"
	TeamCreated          = "team.created"
	TeamUpdated          = "team.updated"
	TeamDeleted          = "team.deleted"
	AutomationCreated    = "automation.rule_created"
	AutomationUpdated    = "automation.rule_updated"
	AutomationDeleted    = "automation.rule_deleted"
	FlowCreated          = "flow.created"
	FlowUpdated          = "flow.updated"
	FlowDeleted          = "flow.deleted"
	ProcessSaved         = "process.saved"
	ProcessDeleted       = "process.deleted"
	RoutingUpdated       = "routing.updated"
	SavedReplyChanged    = "saved_reply.changed"
	SavedReplyDeleted    = "saved_reply.deleted"
	PrivacyUpdated       = "privacy.updated"
	ContactExported      = "contact.exported"
	ContactDeleted       = "contact.deleted"
	RetentionApplied     = "retention.applied"
)

// Labels are human-readable names for the actions.
var Labels = map[string]string{
	LoginSucceeded:       "Logged in",
	LoginFailed:          "Failed login",
	Logout:               "Logged out",
	PasswordResetRequest: "Requested a password reset",
	PasswordSet:          "Set a password from an email link",
	PasswordChanged:      "Changed password",
	TwoFactorEnabled:     "Turned on two-step login",
	TwoFactorDisabled:    "Turned off two-step login",
	TwoFactorChanged:     "Moved two-step login to a new app",
	RecoveryCodesRenewed: "Created new recovery codes",
	RecoveryCodeUsed:     "Logged in with a recovery code",
	UserInvited:          "Invited a user",
	UserInviteResent:     "Resent an invitation",
	UserUpdated:          "Changed a user",
	UserDisabled:         "Disabled a user",
	UserEnabled:          "Re-enabled a user",
	UserTwoFactorReset:   "Reset a user's two-step login",
	AdminBootstrapped:    "First admin created",
	SessionRevoked:       "Logged out a device",
	SessionsRevoked:      "Logged out all other devices",
	SettingsUpdated:      "Changed company settings",
	IntegrationCreated:   "Connected an integration",
	IntegrationUpdated:   "Changed an integration",
	IntegrationEnabled:   "Turned on an integration",
	IntegrationDisabled:  "Turned off an integration",
	KnowledgeAdded:       "Added to the knowledge base",
	KnowledgeDeleted:     "Removed from the knowledge base",
	AISettingsUpdated:    "Changed the AI assistant",
	TeamCreated:          "Created a team",
	TeamUpdated:          "Changed a team",
	TeamDeleted:          "Deleted a team",
	AutomationCreated:    "Created an automation rule",
	AutomationUpdated:    "Changed an automation rule",
	AutomationDeleted:    "Deleted an automation rule",
	FlowCreated:          "Created a chat menu",
	FlowUpdated:          "Changed a chat menu",
	FlowDeleted:          "Deleted a chat menu",
	ProcessSaved:         "Saved a ticket process",
	ProcessDeleted:       "Deleted a ticket process",
	RoutingUpdated:       "Changed automatic assignment",
	SavedReplyChanged:    "Saved a reply",
	SavedReplyDeleted:    "Deleted a saved reply",
	PrivacyUpdated:       "Changed privacy settings",
	ContactExported:      "Downloaded a customer's data",
	ContactDeleted:       "Deleted a customer's data",
	RetentionApplied:     "Deleted old data (retention period)",
}

// Entry is one audit record.
type Entry struct {
	OrgID      uuid.UUID
	ActorID    *uuid.UUID // nil for system actions or unknown users
	Action     string
	TargetType string // such as "user"
	TargetID   string
	Meta       map[string]any
}

type requestInfoKey struct{}

type requestInfo struct{ ip, userAgent string }

// WithRequest stores the client's IP and browser for entries recorded later
// in the same request.
func WithRequest(ctx context.Context, ip, userAgent string) context.Context {
	if len(userAgent) > 255 {
		userAgent = userAgent[:255]
	}
	return context.WithValue(ctx, requestInfoKey{}, requestInfo{ip, userAgent})
}

// Record saves an entry. Pass a transaction-bound store.Queries to save it
// together with the change it describes.
func Record(ctx context.Context, q store.Querier, e Entry) error {
	meta := []byte("{}")
	if len(e.Meta) > 0 {
		b, err := json.Marshal(e.Meta)
		if err != nil {
			return err
		}
		meta = b
	}
	info, _ := ctx.Value(requestInfoKey{}).(requestInfo)
	return q.CreateAuditLog(ctx, store.CreateAuditLogParams{
		OrganizationID: e.OrgID,
		ActorUserID:    e.ActorID,
		Action:         e.Action,
		TargetType:     e.TargetType,
		TargetID:       e.TargetID,
		Ip:             info.ip,
		UserAgent:      info.userAgent,
		Metadata:       meta,
	})
}
