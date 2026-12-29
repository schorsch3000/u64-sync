package mqtt

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/schorsch3000/u64-sync/internal/store"
)

const redacted = "**REDACTED**"

// maxErrors caps the published list of failing files.
const maxErrors = 100

// secretKey reports whether a device configuration item holds a secret. Matching is by
// name: the REST API says nothing about which items are secret.
func secretKey(key string) bool {
	k := strings.ToLower(key)
	for _, w := range []string{"password", "passphrase", "passwd", "secret", "token", "psk"} {
		if strings.Contains(k, w) {
			return true
		}
	}
	// "key" only as a word, so "Keyboard ..." is not caught
	for _, w := range strings.FieldsFunc(k, func(r rune) bool { return !(r >= 'a' && r <= 'z') }) {
		if w == "key" || w == "keys" {
			return true
		}
	}
	return false
}

// mask hides the value of a secret item. Empty stays empty: it tells that nothing is set.
func mask(key, value string) string {
	if value != "" && secretKey(key) {
		return redacted
	}
	return value
}

// segment makes s usable as one topic level: '/', '+', '#' and NUL would change the
// topic structure or are not allowed.
func segment(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '/', '+', '#', 0:
			return '_'
		}
		return r
	}, s)
	if s == "" {
		return "_"
	}
	return s
}

// leaf formats a value as the plain text of its topic.
func leaf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case time.Time:
		if x.IsZero() {
			return ""
		}
		return x.UTC().Format(time.RFC3339)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// flatten turns the nested tree into one topic per leaf below prefix. A topic with an
// empty payload would delete the retained message, so empty leaves are left out: an
// empty value and an absent value are the same thing in the topic tree.
func flatten(prefix string, tree map[string]any) map[string]string {
	out := map[string]string{}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		if m, ok := v.(map[string]any); ok {
			for k, sub := range m {
				walk(path+"/"+segment(k), sub)
			}
			return
		}
		if s := leaf(v); s != "" {
			out[path] = s
		}
	}
	for k, v := range tree {
		walk(prefix+"/"+segment(k), v)
	}
	return out
}

type failure struct {
	File    string `json:"file"`
	Root    string `json:"root"`
	Path    string `json:"path"`
	Fails   int    `json:"fails"`
	Error   string `json:"error"`
	NextTry string `json:"next_try"`
}

// errorList is the JSON array published at <prefix>/errors.
func errorList(ps []store.Problem) string {
	list := make([]failure, 0, len(ps))
	for _, p := range ps {
		f := failure{File: p.Root + "/" + p.Path, Root: p.Root, Path: p.Path, Fails: p.Fails, Error: p.Err}
		if p.NextTry > 0 {
			f.NextTry = time.Unix(p.NextTry, 0).UTC().Format(time.RFC3339)
		}
		list = append(list, f)
	}
	b, _ := json.Marshal(list)
	return string(b)
}

func percent(done, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(done*1000/total) / 10
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// parseSetting reads a setting value: digits only, within [lo, hi]. Signs, fractions,
// units and text are all invalid.
func parseSetting(payload string, lo, hi int) (int, error) {
	s := strings.TrimSpace(payload)
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("not a non-negative integer")
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < lo || n > hi {
		return 0, fmt.Errorf("out of range %d..%d", lo, hi)
	}
	return n, nil
}
