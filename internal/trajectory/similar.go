package trajectory

import (
	"cmp"
	"hash/fnv"
	"math"
	"slices"
	"strings"
	"unicode"
)

const shingleWords = 5

// normalizeText lowers s and makes every run of white space one space.
func normalizeText(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), unicode.IsSpace), " ")
}

// shingles are the hashes of s's runs of five words (of all its words when it has fewer), sorted
// and each once.
func shingles(s string) []uint64 {
	words := strings.FieldsFunc(strings.ToLower(s), unicode.IsSpace)
	if len(words) == 0 {
		return nil
	}
	n := min(shingleWords, len(words))
	out := make([]uint64, 0, len(words)-n+1)
	for i := 0; i+n <= len(words); i++ {
		h := fnv.New64a()
		for _, w := range words[i : i+n] {
			h.Write([]byte(w))
			h.Write([]byte{0})
		}
		out = append(out, h.Sum64())
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// sketch keeps a set's smallest hashes: enough to estimate how alike two long texts are.
func sketch(set []uint64, n int) []uint64 {
	slices.SortFunc(set, func(a, b uint64) int { return cmp.Compare(mix(a), mix(b)) })
	set = slices.Clone(set[:min(n, len(set))])
	slices.Sort(set)
	return set
}

// mix spreads a hash's bits (splitmix64's finalizer): FNV's order follows the text's last bytes.
func mix(x uint64) uint64 {
	x = (x ^ x>>30) * 0xbf58476d1ce4e5b9
	x = (x ^ x>>27) * 0x94d049bb133111eb
	return x ^ x>>31
}

// jaccard of two sorted sets.
func jaccard(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	both := 0
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] == b[j]:
			both, i, j = both+1, i+1, j+1
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return float64(both) / float64(len(a)+len(b)-both)
}

// similarPairs calls f(i, j), i < j, for every two different sets at least threshold alike, and
// answers each set's first equal one (itself when there's none before it): f gets only those.
//
// Two sets that alike share at least threshold of the larger one, so with one order for all of
// them, rarest first, they share one of their first n - ceil(threshold*n) + 1 elements: only sets
// that do are compared. Common passages are at the end of that order, and cost nothing.
func similarPairs(sets [][]uint64, threshold float64, f func(i, j int)) []int {
	first := make([]int, len(sets))
	seen := map[string]int{}
	count := map[uint64]int{}
	for i, set := range sets {
		first[i] = i
		if len(set) == 0 {
			continue
		}
		var key strings.Builder
		for _, x := range set {
			for s := 0; s < 64; s += 8 {
				key.WriteByte(byte(x >> s))
			}
		}
		if at, ok := seen[key.String()]; ok {
			first[i] = at
			continue
		}
		seen[key.String()] = i
		for _, x := range set {
			count[x]++
		}
	}
	index := map[uint64][]int{}
	for j, set := range sets {
		if first[j] != j || len(set) == 0 {
			continue
		}
		byRarity := slices.Clone(set)
		slices.SortFunc(byRarity, func(a, b uint64) int { return cmp.Or(cmp.Compare(count[a], count[b]), cmp.Compare(a, b)) })
		prefix := byRarity[:len(set)-int(math.Ceil(threshold*float64(len(set))-1e-9))+1]
		var near []int
		for _, x := range prefix {
			near = append(near, index[x]...)
			index[x] = append(index[x], j)
		}
		slices.Sort(near)
		for _, i := range slices.Compact(near) {
			if jaccard(sets[i], set) >= threshold {
				f(i, j)
			}
		}
	}
	return first
}

// groups is a union-find over names.
type groups map[string]string

func (g groups) find(x string) string {
	p, ok := g[x]
	if !ok || p == x {
		g[x] = x
		return x
	}
	root := g.find(p)
	g[x] = root
	return root
}

func (g groups) join(a, b string) {
	a, b = g.find(a), g.find(b)
	if a != b {
		g[max(a, b)] = min(a, b)
	}
}
