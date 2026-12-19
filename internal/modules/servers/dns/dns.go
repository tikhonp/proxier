// Package dns gets a server's hostname pointing at its IP: a Driver writes the
// record at a provider and a Waiter watches resolvers until they see it.
package dns

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Record is a DNS record Proxier created, as stored with the server.
type Record struct {
	Provider, ZoneID, Zone, Name, Type, Content, RecordID string
}

// ConflictError says a record Proxier did not create already sits at the name.
type ConflictError struct{ Name, Content, Comment string }

func (e *ConflictError) Error() string {
	if e.Comment != "" {
		return fmt.Sprintf("dns: %s already points to %s (comment %q)", e.Name, e.Content, e.Comment)
	}
	return fmt.Sprintf("dns: %s already points to %s", e.Name, e.Content)
}

var (
	ErrNotVisible    = errors.New("dns: the record is not visible on every resolver yet")
	ErrNotCovered    = errors.New("dns: the name is in none of the allowed zones")
	ErrNotConfigured = errors.New("dns: the DNS provider is not configured")
)

// Kept is why Remove left a record alone.
type Kept struct{ Reason string }

// Driver writes and removes server A records.
type Driver interface {
	Ensure(ctx context.Context, name, ip, serverName string, overwrite bool) (Record, error)
	Remove(ctx context.Context, r Record, serverName, ip string) (removed bool, kept Kept, err error)
	Covers(ctx context.Context, name string) (zone string, ok bool, err error)
}

// Comment is the mark on every record Proxier writes.
func Comment(serverName string) string { return "proxier:" + serverName }

// ZoneFor picks the longest of zones that name is, or is a subdomain of.
func ZoneFor(name string, zones []string) (string, bool) {
	name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
	best := ""
	for _, z := range zones {
		z = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(z), "."))
		if z != "" && (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best, best != ""
}

// SplitZones turns the comma-separated setting into a list.
func SplitZones(s string) []string {
	var out []string
	for _, z := range strings.Split(s, ",") {
		if z = strings.TrimSpace(z); z != "" {
			out = append(out, z)
		}
	}
	return out
}
