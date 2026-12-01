// Package match does fuzzy name comparison tuned for Indian business and
// personal names as they appear across PAN, GST, Udyam, IEC and Aadhaar.
package match

import (
	"sort"
	"strings"
	"unicode"
)

// Abbreviations normalised to a canonical form before comparison.
var canonical = map[string]string{
	"PVT": "PRIVATE", "PRIV": "PRIVATE",
	"LTD": "LIMITED", "LTD.": "LIMITED",
	"CO": "COMPANY", "COMP": "COMPANY",
	"CORP": "CORPORATION", "CORPN": "CORPORATION",
	"INTL": "INTERNATIONAL",
	"ENT":  "ENTERPRISES", "ENTERPRISE": "ENTERPRISES",
	"IND": "INDUSTRIES", "INDUSTRY": "INDUSTRIES",
	"MFG":  "MANUFACTURING",
	"TECH": "TECHNOLOGIES", "TECHNOLOGY": "TECHNOLOGIES",
	"SVCS": "SERVICES", "SERVICE": "SERVICES",
	"BROS": "BROTHERS",
	"&":    "AND",
}

// Tokens that carry no identity information.
var stopwords = map[string]bool{
	"MS": true, "MESSRS": true, "THE": true,
	"SHRI": true, "SRI": true, "SMT": true, "KUM": true, "KUMARI": true,
	"MR": true, "MRS": true, "MISS": true, "DR": true,
}

// Normalize upper-cases, strips honorifics/punctuation and canonicalises
// common abbreviations. "M/s. Nimbus Retail Pvt. Ltd." => "NIMBUS RETAIL PRIVATE LIMITED".
func Normalize(s string) string {
	return strings.Join(tokens(s), " ")
}

func tokens(s string) []string {
	s = strings.ToUpper(s)
	s = strings.ReplaceAll(s, "M/S", " ")
	s = strings.ReplaceAll(s, "&", " AND ")
	s = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return ' '
	}, s)
	var out []string
	for _, t := range strings.Fields(s) {
		if stopwords[t] {
			continue
		}
		if c, ok := canonical[t]; ok {
			t = c
		}
		out = append(out, t)
	}
	return out
}

// Score returns a similarity in [0,1].
//
// It blends a token-set ratio (tolerant of a missing middle name or a
// re-ordered name) with a token-sort ratio (which penalises a name that is a
// small subset of the other, e.g. "KUMAR" vs "RAJESH KUMAR"). Single-letter
// initials are expanded against the other name first ("R K SHARMA" vs
// "RAJESH KUMAR SHARMA").
func Score(a, b string) float64 {
	ta, tb := tokens(a), tokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	ta = expandInitials(ta, tb)
	tb = expandInitials(tb, ta)

	sa, sb := sortedJoin(ta), sortedJoin(tb)
	if sa == sb {
		return 1
	}
	sortRatio := ratio(sa, sb)
	return 0.5*tokenSetRatio(ta, tb) + 0.5*sortRatio
}

func expandInitials(ts, other []string) []string {
	have := map[string]bool{}
	for _, t := range ts {
		have[t] = true
	}
	out := make([]string, len(ts))
	copy(out, ts)
	for i, t := range out {
		if len(t) != 1 {
			continue
		}
		for _, o := range other {
			if len(o) > 1 && o[0] == t[0] && !have[o] {
				out[i] = o
				have[o] = true
				break
			}
		}
	}
	return out
}

func tokenSetRatio(ta, tb []string) float64 {
	setA, setB := toSet(ta), toSet(tb)
	var inter, onlyA, onlyB []string
	for t := range setA {
		if setB[t] {
			inter = append(inter, t)
		} else {
			onlyA = append(onlyA, t)
		}
	}
	for t := range setB {
		if !setA[t] {
			onlyB = append(onlyB, t)
		}
	}
	sort.Strings(inter)
	sort.Strings(onlyA)
	sort.Strings(onlyB)

	base := strings.Join(inter, " ")
	ca := strings.TrimSpace(base + " " + strings.Join(onlyA, " "))
	cb := strings.TrimSpace(base + " " + strings.Join(onlyB, " "))

	best := ratio(ca, cb)
	if base != "" {
		best = max(best, ratio(base, ca), ratio(base, cb))
	}
	return best
}

// ratio is the normalised Indel similarity: 2*LCS / (len(a)+len(b)).
func ratio(a, b string) float64 {
	ra, rb := []rune(a), []rune(b)
	total := len(ra) + len(rb)
	if total == 0 {
		return 1
	}
	return float64(2*lcs(ra, rb)) / float64(total)
}

func lcs(a, b []rune) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			if a[i-1] == b[j-1] {
				cur[j] = prev[j-1] + 1
			} else {
				cur[j] = max(prev[j], cur[j-1])
			}
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

func sortedJoin(ts []string) string {
	c := append([]string(nil), ts...)
	sort.Strings(c)
	return strings.Join(c, " ")
}

func toSet(ts []string) map[string]bool {
	m := make(map[string]bool, len(ts))
	for _, t := range ts {
		m[t] = true
	}
	return m
}
