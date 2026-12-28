package console

// Permissions. Each role has its own and every lower role's.
const (
	PermView        = "view"         // every screen, read only
	PermKill        = "kill"         // kill switches for a symbol, client or account (on/off); cancel all
	PermKillGlobal  = "kill.global"  // the global kill switch
	PermRiskRequest = "risk.request" // request limit changes
	PermAudit       = "audit"        // read the audit log
	PermApprove     = "approve"      // approve or reject requested changes
	PermExchanges   = "exchanges"    // test, add and edit OKX accounts; enable an account
	PermUsers       = "users"        // manage users
	PermHA          = "ha"           // switch the active node
	// PermCounterparties: request changes to FXCubic logon details and
	// symbol names.
	PermCounterparties = "counterparties"
)

var rolePerms = map[string][]string{
	RoleViewer: {PermView},
	RoleDealer: {PermView, PermKill},
	RoleRisk:   {PermView, PermKill, PermKillGlobal, PermRiskRequest, PermAudit},
	RoleAdmin:  {PermView, PermKill, PermKillGlobal, PermRiskRequest, PermAudit, PermApprove, PermExchanges, PermUsers, PermHA, PermCounterparties},
}

// Can reports whether role has perm.
func Can(role, perm string) bool {
	for _, p := range rolePerms[role] {
		if p == perm {
			return true
		}
	}
	return false
}

// PermsOf lists a role's permissions.
func PermsOf(role string) []string { return append([]string(nil), rolePerms[role]...) }
