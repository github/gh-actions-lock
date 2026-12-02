// Package tag lists tags and classifies versions.
package tag

import (
	"context"
	"regexp"
	"strings"
	"time"

	parserlock "github.com/github/actions-lockfile/go/pkg/lockfile"
)

// CooldownConfig is the configured minimum release age per action.
// DefaultDays applies to every action; RepoOverrides sets a per-repo
// (owner/name) value that wins over the default. Include and Exclude are
// Dependabot's glob filters on owner/name: when Include is set only matching
// actions get a cooldown, and Exclude always wins.
type CooldownConfig struct {
	DefaultDays   int
	RepoOverrides map[string]int
	Include       []string
	Exclude       []string
}

// CooldownDays returns the cooldown period for a repo, falling back to the default.
func (c CooldownConfig) CooldownDays(owner, repo string) int {
	nwo := owner + "/" + repo
	if matchesAny(c.Exclude, nwo) || len(c.Include) > 0 && !matchesAny(c.Include, nwo) {
		return 0
	}
	if days, ok := c.RepoOverrides[nwo]; ok {
		return days
	}
	// Override keys may be written with different owner/repo casing than the
	// canonicalized lookup; fall back to a case-insensitive match.
	want := strings.ToLower(nwo)
	for k, days := range c.RepoOverrides {
		if strings.ToLower(k) == want {
			return days
		}
	}
	return c.DefaultDays
}

// matchesAny reports whether name matches one of Dependabot's patterns, which
// it checks with Ruby's File.fnmatch? and no flags: `*` also matches `/`, and
// `[...]`, `[!...]` and `\` escapes work. Names compare case-insensitively
// because GitHub owner and repository names do.
func matchesAny(patterns []string, name string) bool {
	for _, p := range patterns {
		expr, ok := fnmatchRegexp(p)
		if !ok {
			continue
		}
		if ok, _ := regexp.MatchString("(?i)^"+expr+"$", name); ok {
			return true
		}
	}
	return false
}

// fnmatchRegexp translates a File.fnmatch? pattern into a regexp. ok is false
// for a pattern with an unclosed `[`, which fnmatch never matches.
func fnmatchRegexp(pattern string) (string, bool) {
	var b strings.Builder
	rs := []rune(pattern)
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == '\\' && i+1 < len(rs):
			i++
			b.WriteString(regexp.QuoteMeta(string(rs[i])))
		case r == '*':
			b.WriteString(".*")
		case r == '?':
			b.WriteString(".")
		case r == '[':
			class, end, ok := fnmatchClass(rs, i)
			if !ok {
				return "", false
			}
			b.WriteString(class)
			i = end
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return b.String(), true
}

// fnmatchClass translates the bracket expression starting at rs[start] and
// returns the index of its closing `]`. As in fnmatch, the first `]` always
// closes the set, so `[]` matches nothing and `[!]` matches any character.
func fnmatchClass(rs []rune, start int) (string, int, bool) {
	i := start + 1
	negate := i < len(rs) && (rs[i] == '!' || rs[i] == '^')
	if negate {
		i++
	}
	var set strings.Builder
	for ; i < len(rs); i++ {
		switch r := rs[i]; {
		case r == ']':
			switch {
			case set.Len() > 0 && negate:
				return "[^" + set.String() + "]", i, true
			case set.Len() > 0:
				return "[" + set.String() + "]", i, true
			case negate:
				return ".", i, true
			default:
				return `[^\x00-\x{10FFFF}]`, i, true
			}
		case r == '\\' && i+1 < len(rs):
			i++
			if rs[i] == '-' {
				set.WriteString(`\-`)
			} else {
				set.WriteString(regexp.QuoteMeta(string(rs[i])))
			}
		case r == '-':
			set.WriteRune(r)
		default:
			set.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return "", 0, false
}

// CooledTag holds back a floating version ref (v4, v4.2) whose current
// release is younger than days. It returns the newest stable release in the
// ref's version family that is older than the current one and at least days
// old, with the commit its tag points at. ok is false when ref is not a
// floating version tag, its current release clears the cooldown or has no
// release date, or no older release qualifies; the caller then keeps the
// ref's current target.
func (tl *Lister) CooledTag(ctx context.Context, owner, repo, ref string, days int, now time.Time) (Info, bool) {
	refSV, ok := ParseVersion(ref)
	if days <= 0 || !ok || refSV.IsFull() {
		return Info{}, false
	}
	all, err := tl.ListTags(ctx, owner, repo)
	if err != nil {
		return Info{}, false
	}
	sha := ""
	for _, t := range all {
		if t.Name == ref {
			sha = t.SHA
			break
		}
	}
	if sha == "" {
		return Info{}, false
	}
	current, err := tl.BestPatchTagForSHA(ctx, owner, repo, sha, ref)
	if err != nil || current == "" {
		return Info{}, false
	}
	window := time.Duration(days) * 24 * time.Hour
	released := func(name string) (time.Time, bool) {
		t, err := time.Parse(time.RFC3339, tl.ReleaseDate(owner, repo, name))
		return t, err == nil
	}
	if at, ok := released(current); !ok || now.Sub(at) >= window {
		return Info{}, false
	}
	currentSV, _ := ParseVersion(current)
	var best parserlock.SemVer
	var bestTag Info
	found := false
	for _, t := range all {
		sv, ok := ParseVersion(t.Name)
		if !ok || !sv.IsFull() || !sv.IsStable() || !sameVersionFamily(sv, refSV) || !currentSV.Greater(sv) {
			continue
		}
		if at, ok := released(t.Name); !ok || now.Sub(at) < window {
			continue
		}
		if !found || sv.Greater(best) {
			best, bestTag, found = sv, t, true
		}
	}
	return bestTag, found
}
