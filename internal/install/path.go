// Package install puts lca.exe in a per-user folder, puts that folder on the user's PATH and removes
// both again. It never needs administrator rights.
package install

import "strings"

const listSep = ";"

func normEntry(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "/", `\`)
	return strings.ToLower(strings.TrimRight(p, `\`))
}

// AddEntry appends dir to a semicolon-separated PATH value unless it is already listed.
func AddEntry(list, dir string) (string, bool) {
	for _, e := range strings.Split(list, listSep) {
		if normEntry(e) == normEntry(dir) {
			return list, false
		}
	}
	if strings.TrimSpace(list) == "" {
		return dir, true
	}
	return strings.TrimRight(list, listSep) + listSep + dir, true
}

// RemoveEntry removes every occurrence of dir from a PATH value and keeps all other entries as they were.
func RemoveEntry(list, dir string) (string, bool) {
	var kept []string
	removed := false
	for _, e := range strings.Split(list, listSep) {
		if normEntry(e) == normEntry(dir) {
			removed = true
			continue
		}
		kept = append(kept, e)
	}
	if !removed {
		return list, false
	}
	return strings.Join(kept, listSep), true
}

// HasEntry reports whether dir is listed in a PATH value.
func HasEntry(list, dir string) bool {
	_, added := AddEntry(list, dir)
	return !added
}
