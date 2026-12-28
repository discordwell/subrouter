package main

import (
	"slices"
	"strings"
)

// One metric for every "did you mean" (PATCHES §46.7, §136): a reset's near
// miss of an account, a mistyped command and a new account one character from
// an existing one. Each caller says which distance is near for it; none of
// them runs what it suggests.

// editDistance is the optimal-string-alignment edit distance: an insert,
// delete, substitution or swap of two neighbours counts one.
func editDistance(a, b string) int {
	x, y := []rune(a), []rune(b)
	d := make([][]int, len(x)+1)
	for i := range d {
		d[i] = make([]int, len(y)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(x); i++ {
		for j := 1; j <= len(y); j++ {
			cost := 1
			if x[i-1] == y[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && x[i-1] == y[j-2] && x[i-2] == y[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(x)][len(y)]
}

// closestNames is the candidates nearest typed, compared without regard to
// case, when near(distance, letters) holds for that distance, letters being
// typed's length. A candidate equal to typed is never a near miss, and
// candidates that differ only in case count once, by their first spelling.
// They come back in the order given.
func closestNames(typed string, candidates []string, near func(distance, letters int) bool) []string {
	want := strings.ToLower(strings.TrimSpace(typed))
	letters := len([]rune(want))
	best, seen := -1, map[string]bool{}
	var closest []string
	for _, name := range candidates {
		lower := strings.ToLower(name)
		if seen[lower] {
			continue
		}
		seen[lower] = true
		distance := editDistance(want, lower)
		if distance == 0 || !near(distance, letters) {
			continue
		}
		switch {
		case best < 0 || distance < best:
			best, closest = distance, []string{name}
		case distance == best:
			closest = append(closest, name)
		}
	}
	return closest
}

// commandNearMiss is the one candidate a mistyped command word is a near miss
// of: the same word in another case (sr Status), one edit away, or two for a
// word of six letters or more. A word of under two letters is a near miss of
// nothing: blank (an unset variable) or one letter, it is one edit from g,
// which switches the account, and holds no typo to guess from. Of several
// equally near, the one with the same letters is meant: stauts is status with
// two of them swapped, before it is stats with one too many. With no such one
// there is no guess to offer (git suggests only when it finds one), and ok is
// false.
func commandNearMiss(typed string, candidates []string) (string, bool) {
	word := strings.TrimSpace(typed)
	if len([]rune(word)) < 2 {
		return "", false
	}
	for _, name := range candidates {
		if name != word && strings.EqualFold(name, word) {
			return name, true
		}
	}
	closest := closestNames(word, candidates, func(distance, letters int) bool {
		return distance == 1 || (distance == 2 && letters >= 6)
	})
	if len(closest) > 1 {
		letters := func(of string) string { return string(slices.Sorted(slices.Values([]rune(strings.ToLower(of))))) }
		closest = slices.DeleteFunc(closest, func(name string) bool { return letters(name) != letters(word) })
	}
	if len(closest) != 1 {
		return "", false
	}
	return closest[0], true
}

func didYouMean(command string) string {
	return ". Did you mean: " + command
}
