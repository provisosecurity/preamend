// Package versions compares the version strings infrastructure uses, which
// are rarely clean semver: "1.30" (EKS), "1.30.5-gke.1014001" (GKE),
// "POSTGRES_15" (Cloud SQL), "v1.29.0-eksbuild.1" (EKS add-ons), "6.3.1"
// (Helm charts). It reads every run of digits as one part, in order, and
// the rest of the string as the version's shape.
package versions

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
)

// Jumps, smallest first. A jump names the largest part that may change.
const (
	Patch = "patch" // first two parts stay: 6.3.1 -> 6.3.4, 1.30.4-gke.1 -> 1.30.5-gke.7
	Minor = "minor" // first part stays: 6.3.1 -> 6.5.0, EKS 1.30 -> 1.31
	Major = "major" // first part goes up by at most one: POSTGRES_15 -> POSTGRES_16
)

// jumps is in order of size. "" is no jump.
var jumps = []string{"", Patch, Minor, Major}

// ValidJump reports whether j is one of Patch, Minor, Major.
func ValidJump(j string) bool { return slices.Index(jumps, j) > 0 }

// Larger reports whether jump a is larger than jump b.
func Larger(a, b string) bool { return slices.Index(jumps, a) > slices.Index(jumps, b) }

var digits = regexp.MustCompile(`\d+`)

// Version is a parsed version string.
type Version struct {
	Parts []int
	Shape string // the string with every digit run replaced by #
}

// Parse reads s. It fails only when s has no digits at all.
func Parse(s string) (Version, error) {
	runs := digits.FindAllString(s, -1)
	if len(runs) == 0 {
		return Version{}, fmt.Errorf("%q has no version number", s)
	}
	v := Version{Shape: digits.ReplaceAllString(s, "#")}
	for _, r := range runs {
		n, err := strconv.Atoi(r)
		if err != nil {
			return Version{}, fmt.Errorf("%q: part %s is too large", s, r)
		}
		v.Parts = append(v.Parts, n)
	}
	return v, nil
}

// Compare returns -1, 0 or 1. Versions of different shapes don't compare;
// callers check SameShape first.
func Compare(a, b Version) int { return slices.Compare(a.Parts, b.Parts) }

// SameShape is false for a switch of kind, not version: POSTGRES_15 to
// MYSQL_8_0, or a release to a pre-release (6.4.0 to 6.4.0-rc.1).
func SameShape(a, b Version) bool { return a.Shape == b.Shape }

// JumpOf names the jump from a to b: Patch, Minor, Major, or "" when a and
// b are equal.
func JumpOf(a, b Version) string {
	switch {
	case part(a, 0) != part(b, 0):
		return Major
	case part(a, 1) != part(b, 1):
		return Minor
	case Compare(a, b) != 0:
		return Patch
	}
	return ""
}

func part(v Version, i int) int {
	if i < len(v.Parts) {
		return v.Parts[i]
	}
	return -1
}

// IsUpgrade reports whether from to to is an upgrade within jump: same
// shape, strictly forward, and no larger than the jump. A major jump may
// raise the first part by one, never more.
func IsUpgrade(from, to, jump string) bool {
	a, err1 := Parse(from)
	b, err2 := Parse(to)
	if err1 != nil || err2 != nil || !SameShape(a, b) || Compare(a, b) >= 0 {
		return false
	}
	j := JumpOf(a, b)
	return !Larger(j, jump) && (j != Major || b.Parts[0]-a.Parts[0] == 1)
}
