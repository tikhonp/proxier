// Package i18n is Proxier's small message catalog: two languages compiled in,
// each module's texts as a Go map with EN and RU side by side, so a missing
// translation is a test failure and not a runtime surprise.
package i18n

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type Lang string

const (
	EN Lang = "en"
	RU Lang = "ru"
)

var Langs = []Lang{EN, RU}

func (l Lang) Valid() bool { return slices.Contains(Langs, l) }

// Message is one text in both languages. Plural texts hold their forms
// separated by "|": EN one|other, RU one|few|many.
type Message struct{ EN, RU string }

type Messages map[string]Message

func Merge(sets ...Messages) Messages {
	n := 0
	for _, s := range sets {
		n += len(s)
	}
	out := make(Messages, n)
	for _, s := range sets {
		maps.Copy(out, s)
	}
	return out
}

type Args map[string]any

// PlainArgs converts a JSON/event payload map into Args, formatting whole
// numbers without thousands grouping so IDs and counts stay plain.
func PlainArgs(m map[string]any) Args {
	out := make(Args, len(m))
	for k, v := range m {
		switch x := v.(type) {
		case float64:
			if x == float64(int64(x)) {
				out[k] = strconv.FormatInt(int64(x), 10)
			} else {
				out[k] = x
			}
		case int:
			out[k] = strconv.Itoa(x)
		case int64:
			out[k] = strconv.FormatInt(x, 10)
		default:
			out[k] = v
		}
	}
	return out
}

func Truncate(s string, maxRunes int, suffix string) string {
	if r := []rune(s); len(r) > maxRunes {
		return string(r[:maxRunes]) + suffix
	}
	return s
}

type Catalog struct {
	mu    sync.RWMutex
	msgs  map[string]Message
	owner map[string]string
}

func NewCatalog() *Catalog {
	return &Catalog{msgs: map[string]Message{}, owner: map[string]string{}}
}

var placeholder = regexp.MustCompile(`\{([a-z_][a-z0-9_]*)\}`)

func placeholders(s string) []string {
	s = strings.ReplaceAll(s, "{{", "")
	var out []string
	for _, m := range placeholder.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func (c *Catalog) Add(module string, m Messages) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for k, msg := range m {
		switch {
		case msg.EN == "" || msg.RU == "":
			errs = append(errs, fmt.Errorf("i18n: %s: %q is missing a language", module, k))
		case !slices.Equal(placeholders(msg.EN), placeholders(msg.RU)):
			errs = append(errs, fmt.Errorf("i18n: %s: %q has different placeholders in EN and RU", module, k))
		}
		if o, dup := c.owner[k]; dup {
			errs = append(errs, fmt.Errorf("i18n: %s: %q is already defined by %s", module, k, o))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for k, msg := range m {
		c.msgs[k], c.owner[k] = msg, module
	}
	return nil
}

func (c *Catalog) Has(key string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	_, ok := c.msgs[key]
	return ok
}

func (c *Catalog) Keys() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Sorted(maps.Keys(c.msgs))
}

func (c *Catalog) get(key string) (Message, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.msgs[key]
	return m, ok
}
