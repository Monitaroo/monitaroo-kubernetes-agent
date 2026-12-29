package kube

import (
	"math"
	"strconv"
	"strings"
)

// Quantity est une quantité de Kubernetes telle que l'API l'écrit : « 250m », « 512Mi », « 2 », « 1e3 ».
type Quantity string

var suffixes = map[string]float64{
	"n": 1e-9, "u": 1e-6, "m": 1e-3, "": 1,
	"k": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15, "E": 1e18,
	"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50, "Ei": 1 << 60,
}

// Value renvoie la quantité en unités (cœurs, octets, pods), et false si elle est absente ou illisible.
func (q Quantity) Value() (float64, bool) {
	s := strings.TrimSpace(string(q))
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' && r != '-' && r != '+' })
	number, suffix := s, ""
	if i >= 0 {
		number, suffix = s[:i], s[i:]
	}
	n, err := strconv.ParseFloat(number, 64)
	if err != nil {
		return 0, false
	}
	// « 1E » vaut un exa, « 1E3 » et « 1e3 » sont des exposants.
	if len(suffix) > 1 && (suffix[0] == 'e' || suffix[0] == 'E') {
		if exp, err := strconv.Atoi(suffix[1:]); err == nil {
			return n * math.Pow10(exp), true
		}
	}
	factor, ok := suffixes[suffix]
	if !ok {
		return 0, false
	}
	return n * factor, true
}
