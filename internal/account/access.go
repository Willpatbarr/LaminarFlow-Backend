/*
╔═ access.go ═══════════════════════════════════════════════════════════════════════════
║  account · who may see what: team membership is the authority
╠═ declares ════════════════════════════════════════════════════════════════════════════
║      InTeam              func
║      InProjectTeam       func
║      CanSeeTicket        func
║      CanSeeDocument      func
║      SharesTeam          func
║      InWorkspace         func
║      IsWorkspaceOwner    func
╠═ reached from ════════════════════════════════════════════════════════════════════════
║      every service that scopes a read or a write (ADR 0009)
╚═══════════════════════════════════════════════════════════════════════════════════════
*/

package account

// ADR 0009. Since team invites, team_member decides what an account may see and change:
// everything a team owns - statuses, projects and all beneath them, labels, aspect types,
// team documents - is reachable only by a member of that team. workspace_member still
// says which workspace an account lives in (registration, `me`, creating a team), and
// nothing more.
//
// These are fragments for the reason WorkspaceOf is: the answer has to sit inside the
// statement whose rows it scopes, so an UPDATE carries the same predicate a SELECT does,
// with no window between a check and a write. They are the only SQL in the module that
// reads team_member for scoping - boundary_test.go grants no other package a read of it -
// so the rule has one definition and a new query cannot quietly write a second.
//
// Every expression argument is SQL text written by this repository, a placeholder or a
// column reference. It is never a value a request supplied. Account expressions are cast
// to uuid here, so "$2" and "$ACCOUNT::uuid" both work.
//
// The aliases inside (lf_tm, lf_p and so on) are chosen not to collide with the aliases
// the calling statements use, so an outer column reference passed in is never shadowed.

/*
┌─ account ───────────────────────────────────────
│  SQL: the account is a member of the team
├─ in ────────────────────────────────────────────
│      teamExpr       string    SQL uuid
│      accountExpr    string    SQL uuid
├─ out ───────────────────────────────────────────
│      string                   boolean EXISTS (…)
├─ example ───────────────────────────────────────
│      InTeam("tm.id", "$2")  →  EXISTS (SELECT 1 FROM team_member …)
*/

// InTeam is the rule itself. Any role counts: owner, admin and member read and write a
// team's work alike; the role matters only for the invite code.
func InTeam(teamExpr, accountExpr string) string {
	return `EXISTS (SELECT 1 FROM team_member lf_tm
	         WHERE lf_tm.team_id = ` + teamExpr + `
	           AND lf_tm.account_id = (` + accountExpr + `)::uuid)`
}

// InProjectTeam is InTeam through a project: the account is a member of the team that
// owns the project.
func InProjectTeam(projectExpr, accountExpr string) string {
	return `EXISTS (SELECT 1 FROM project lf_p
	          JOIN team_member lf_tm ON lf_tm.team_id = lf_p.team_id
	         WHERE lf_p.id = ` + projectExpr + `
	           AND lf_tm.account_id = (` + accountExpr + `)::uuid)`
}

// CanSeeTicket is InTeam through a ticket's project. Archived or not: the caller decides
// whether an archived ticket counts.
func CanSeeTicket(ticketExpr, accountExpr string) string {
	return `EXISTS (SELECT 1 FROM ticket lf_t
	          JOIN project lf_p ON lf_p.id = lf_t.project_id
	          JOIN team_member lf_tm ON lf_tm.team_id = lf_p.team_id
	         WHERE lf_t.id = ` + ticketExpr + `
	           AND lf_tm.account_id = (` + accountExpr + `)::uuid)`
}

/*
┌─ account ───────────────────────────────────────
│  SQL: the account may see the document under alias
├─ in ────────────────────────────────────────────
│      alias          string    the document's alias in the statement, e.g. "d"
│      accountExpr    string    SQL uuid
├─ out ───────────────────────────────────────────
│      string                   boolean
├─ example ───────────────────────────────────────
│      team-less doc, caller shares a team with its creator  →  true
*/

// CanSeeDocument is the document rule, in the order the columns decide it:
//
//   - filed under a project: a member of the project's team;
//   - filed under a team: a member of that team;
//   - filed under neither (a workspace document): its creator, or anyone who shares at
//     least one team of the document's workspace with its creator. A document whose
//     creator is gone (created_by null) is visible only to an owner of its workspace -
//     nobody else can be shown to have a claim on it.
//
// Comments, attachments, review requests, activity and search hits on a document all
// compose this, so they follow the document.
func CanSeeDocument(alias, accountExpr string) string {
	a := alias
	acct := `(` + accountExpr + `)::uuid`

	return `(CASE
	     WHEN ` + a + `.project_id IS NOT NULL THEN ` + InProjectTeam(a+`.project_id`, accountExpr) + `
	     WHEN ` + a + `.team_id IS NOT NULL THEN ` + InTeam(a+`.team_id`, accountExpr) + `
	     WHEN ` + a + `.created_by IS NULL THEN ` + IsWorkspaceOwner(a+`.workspace_id`, accountExpr) + `
	     ELSE ` + a + `.created_by = ` + acct + `
	          OR ` + SharesTeam(a+`.created_by`, accountExpr, a+`.workspace_id`) + `
	   END)`
}

// SharesTeam is true when the two accounts are both members of at least one team of the
// workspace.
func SharesTeam(otherExpr, accountExpr, workspaceExpr string) string {
	return `EXISTS (SELECT 1 FROM team_member lf_a
	          JOIN team_member lf_b ON lf_b.team_id = lf_a.team_id
	          JOIN team lf_team ON lf_team.id = lf_a.team_id
	         WHERE lf_a.account_id = ` + otherExpr + `
	           AND lf_b.account_id = (` + accountExpr + `)::uuid
	           AND lf_team.workspace_id = ` + workspaceExpr + `)`
}

// InWorkspace is workspace membership: what creating a team in a workspace needs, and
// nothing that reads a team's work.
func InWorkspace(workspaceExpr, accountExpr string) string {
	return `EXISTS (SELECT 1 FROM workspace_member lf_wm
	         WHERE lf_wm.workspace_id = ` + workspaceExpr + `
	           AND lf_wm.account_id = (` + accountExpr + `)::uuid)`
}

// IsWorkspaceOwner is the owner role on the workspace.
func IsWorkspaceOwner(workspaceExpr, accountExpr string) string {
	return `EXISTS (SELECT 1 FROM workspace_member lf_wm
	         WHERE lf_wm.workspace_id = ` + workspaceExpr + `
	           AND lf_wm.account_id = (` + accountExpr + `)::uuid
	           AND lf_wm.role = 'owner')`
}

// RoleIn is the account's role on the team as a scalar subquery: owner, admin, member,
// or NULL for no membership. What a team body reports as my_role.
func RoleIn(teamExpr, accountExpr string) string {
	return `(SELECT lf_tm.role FROM team_member lf_tm
	          WHERE lf_tm.team_id = ` + teamExpr + `
	            AND lf_tm.account_id = (` + accountExpr + `)::uuid)`
}
