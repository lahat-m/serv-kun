package pgupgrade

import "strings"

// RoleScript prepares the output of pg_dumpall --roles-only for a cluster
// that has roles of its own already: the image created owner from the env
// file, and an earlier load may have created the rest. It leaves out
//   - CREATE ROLE of a role in existing, which would fail;
//   - every ALTER ROLE of owner, so the cluster's owner keeps the attributes
//     and password the image gave it;
//   - the roles' settings (ALTER ROLE ... SET), which serv-kun reports, as
//     it does the database's, rather than carry.
//
// Every other role keeps its attributes, password, memberships and comment.
func RoleScript(dumpall, owner string, existing map[string]bool) string {
	var b strings.Builder
	for _, line := range strings.SplitAfter(dumpall, "\n") {
		if role, rest, ok := roleStatement(line, "CREATE ROLE "); ok && rest == ";" && existing[role] {
			continue
		}
		if role, rest, ok := roleStatement(line, "ALTER ROLE "); ok &&
			(role == owner || strings.HasPrefix(rest, " SET ") || strings.HasPrefix(rest, " IN DATABASE ") || strings.HasPrefix(rest, " RESET ")) {
			continue
		}
		b.WriteString(line)
	}
	return b.String()
}

// roleStatement reads the role named right after prefix at the start of
// line, as pg_dumpall writes it (in double quotes when it has to be), and
// the rest of the line without its line ending.
func roleStatement(line, prefix string) (role, rest string, ok bool) {
	if !strings.HasPrefix(line, prefix) {
		return "", "", false
	}
	s := strings.TrimRight(line[len(prefix):], "\r\n")
	if !strings.HasPrefix(s, `"`) {
		end := strings.IndexAny(s, " ;")
		if end <= 0 {
			return "", "", false
		}
		return s[:end], s[end:], true
	}
	var id strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			id.WriteByte(s[i])
			continue
		}
		if i+1 < len(s) && s[i+1] == '"' {
			id.WriteByte('"')
			i++
			continue
		}
		return id.String(), s[i+1:], true
	}
	return "", "", false
}
