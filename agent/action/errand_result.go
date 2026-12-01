package action

import (
	"encoding/json"
	"fmt"
	"unicode/utf8"
)

const (
	// stderr gets this share first, so error text survives a large stdout.
	errandResultStderrShare = 64 * 1024
	// A cut moves forward to the next line start only within this distance.
	errandResultLineSearch = 4 * 1024
	// Reserve room for the longest marker with its newline escaped.
	errandResultMarkerReserve = len(`[18446744073709551615 bytes truncated]\n`)
)

// Go versions differ in how they encode the replacement rune for an invalid byte.
var invalidUTF8JSONCost = func() int {
	encoded, _ := json.Marshal("\xff") //nolint:errcheck
	return len(encoded) - 2
}()

// FitWithin keeps the tail of Stdout and Stderr so the result marshals to at most maxJSONBytes.
// The mbus handler calls it only for a reply over its limit, so results that fit are never changed.
func (r ErrandResult) FitWithin(maxJSONBytes int) interface{} {
	empty := r
	empty.Stdout, empty.Stderr = "", ""
	envelope, err := json.Marshal(empty)
	if err != nil {
		return r
	}
	r.Stdout, r.Stderr = fitErrandOutput(r.Stdout, r.Stderr, maxJSONBytes-len(envelope))
	return r
}

// fitErrandOutput keeps the json.Marshal size of stdout plus stderr within budget.
func fitErrandOutput(stdout, stderr string, budget int) (string, string) {
	outCost := jsonStringCost(stdout)
	errCost := jsonStringCost(stderr)

	errBudget := errCost
	if outCost+errCost > budget {
		room := budget
		if outCost > 0 {
			room -= errandResultMarkerReserve // stdout always needs room for its marker
		}
		errBudget = min(errCost, max(min(errandResultStderrShare, room), budget-outCost))
	}
	errText := tailWithin(stderr, errBudget)
	outText := tailWithin(stdout, budget-jsonStringCost(errText))
	return outText, errText
}

func tailWithin(output string, budget int) string {
	if jsonStringCost(output) <= budget {
		return output
	}

	keep := budget - errandResultMarkerReserve
	start := len(output)
	for cost := 0; start > 0; {
		r, size := utf8.DecodeLastRuneInString(output[:start])
		c := jsonRuneCost(r, size)
		if cost+c > keep {
			break
		}
		cost += c
		start -= size
	}

	if start > 0 && output[start-1] != '\n' {
		end := min(start+errandResultLineSearch, len(output))
		for i := start; i < end-1; i++ {
			if output[i] == '\n' {
				start = i + 1
				break
			}
		}
	}

	return fmt.Sprintf("[%d bytes truncated]\n%s", start, output[start:])
}

// jsonStringCost is the length json.Marshal gives s, without the two quotes.
func jsonStringCost(s string) int {
	cost := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		cost += jsonRuneCost(r, size)
		i += size
	}
	return cost
}

// jsonRuneCost matches encoding/json with HTML escaping on, as the agent marshals replies.
func jsonRuneCost(r rune, size int) int {
	switch {
	case r == utf8.RuneError && size == 1:
		return invalidUTF8JSONCost
	case r == '"' || r == '\\' || r == '\n' || r == '\r' || r == '\t' || r == '\b' || r == '\f':
		return 2
	case r < 0x20 || r == '<' || r == '>' || r == '&' || r == '\u2028' || r == '\u2029':
		return 6 // \uXXXX
	default:
		return size
	}
}
