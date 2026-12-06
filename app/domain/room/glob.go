package room

import (
	"path"
	"strings"
)

// PatternsOverlap conservatively checks whether two path or glob patterns could refer to overlapping files.
func PatternsOverlap(aRaw, bRaw string) bool {
	a := strings.ToLower(NormalizePattern(aRaw))
	b := strings.ToLower(NormalizePattern(bRaw))
	if a == "" || b == "" {
		return false
	}
	if a == b || globMatch(a, b) || globMatch(b, a) {
		return true
	}
	aBase := staticPrefix(a)
	bBase := staticPrefix(b)
	if strings.Contains(a, "**") && hasDirPrefix(b, aBase) {
		return true
	}
	if strings.Contains(b, "**") && hasDirPrefix(a, bBase) {
		return true
	}
	if hasWildcard(a) && hasWildcard(b) {
		return aBase == bBase || hasDirPrefix(aBase, bBase) || hasDirPrefix(bBase, aBase)
	}
	return false
}

func hasWildcard(p string) bool { return strings.ContainsAny(p, "*?[") }

func staticPrefix(p string) string {
	idx := strings.IndexAny(p, "*?[")
	if idx < 0 {
		return strings.TrimSuffix(p, "/")
	}
	prefix := p[:idx]
	if slash := strings.LastIndex(prefix, "/"); slash >= 0 {
		return prefix[:slash]
	}
	return ""
}

func hasDirPrefix(target, dir string) bool {
	if dir == "" {
		return true
	}
	target = strings.TrimSuffix(target, "/")
	return target == dir || strings.HasPrefix(target, dir+"/")
}

func globMatch(pattern, target string) bool {
	if !strings.Contains(pattern, "**") {
		ok, err := path.Match(pattern, target)
		return err == nil && ok
	}
	return matchSegments(strings.Split(pattern, "/"), strings.Split(target, "/"))
}

func matchSegments(p, t []string) bool {
	for len(p) > 0 {
		if p[0] == "**" {
			for len(p) > 1 && p[1] == "**" {
				p = p[1:]
			}
			if len(p) == 1 {
				return true
			}
			for i := 0; i <= len(t); i++ {
				if matchSegments(p[1:], t[i:]) {
					return true
				}
			}
			return false
		}
		if len(t) == 0 {
			return false
		}
		ok, err := path.Match(p[0], t[0])
		if err != nil || !ok {
			return false
		}
		p = p[1:]
		t = t[1:]
	}
	return len(t) == 0
}
