package auth

import "github.com/wsbkhairulazryy/minochat/internal/store"

// Permission names one thing a role is allowed to do.
type Permission string

// Permissions used so far. Later phases add conversation and ticket ones.
const (
	PermUsersView      Permission = "users.view"
	PermUsersManage    Permission = "users.manage"
	PermAuditView      Permission = "audit.view"
	PermSystemView     Permission = "system.view"
	PermSettingsManage Permission = "settings.manage"
	PermKnowledge      Permission = "knowledge.manage"
	PermRepliesManage  Permission = "replies.manage"
	PermReportsView    Permission = "reports.view"
	PermPrivacy        Permission = "privacy.manage"
	PermTicketApprove  Permission = "tickets.approve"
)

var rolePermissions = map[store.UserRole][]Permission{
	store.UserRoleAdmin:      {PermUsersView, PermUsersManage, PermAuditView, PermSystemView, PermSettingsManage, PermKnowledge, PermRepliesManage, PermReportsView, PermPrivacy, PermTicketApprove},
	store.UserRoleSupervisor: {PermUsersView, PermAuditView, PermKnowledge, PermRepliesManage, PermReportsView, PermTicketApprove},
	store.UserRoleAgent:      {},
}

// Can reports whether the role has the permission.
func Can(role store.UserRole, p Permission) bool {
	for _, have := range rolePermissions[role] {
		if have == p {
			return true
		}
	}
	return false
}

// Roles lists the roles in display order.
var Roles = []store.UserRole{store.UserRoleAgent, store.UserRoleSupervisor, store.UserRoleAdmin}

// RoleLabel is the role's display name.
func RoleLabel(r store.UserRole) string {
	switch r {
	case store.UserRoleAdmin:
		return "Admin"
	case store.UserRoleSupervisor:
		return "Supervisor"
	case store.UserRoleAgent:
		return "Agent"
	}
	return string(r)
}

// RoleDescription explains what the role can do.
func RoleDescription(r store.UserRole) string {
	switch r {
	case store.UserRoleAdmin:
		return "Everything, including managing users and settings."
	case store.UserRoleSupervisor:
		return "Agent work, plus viewing the team and the audit log."
	case store.UserRoleAgent:
		return "Answers customers and works on tickets."
	}
	return ""
}
