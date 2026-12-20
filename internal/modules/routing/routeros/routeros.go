// Package routeros is pure: RouterOS commands, scripts, parsers, /import
// scanning, and their inverses (docs/integrations/routeros.md, ADR 0010).
package routeros

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Names struct {
	List      string `json:"list"`
	Forwarder string `json:"forwarder"`
}

const (
	InfraPrefix    = "mtvpn:"
	TelegramTag    = "telegram-cidr"
	MaxDomains     = 2000
	Group          = "proxier"
	Success        = "Script file loaded and executed successfully"
	RandomPassword = `[:rndstr length=32 from="abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"]`

	tmplCheck = `:put ("version|" . [/system resource get version]); :put ("board|" . [/system resource get board-name]); ` +
		`:put ("identity|" . [/system identity get name]); :put ("forwarder|" . [:len [/ip dns forwarders find where name="%[2]s"]]); ` +
		`:put ("pin|" . [:len [/ip firewall address-list find where list="%[1]s" comment="mtvpn:doh"]]); ` +
		`:put ("entries|" . [:len [/ip firewall address-list find where list="%[1]s" dynamic=no]])`
	tmplReadDNS = `:foreach e in=[/ip dns static print as-value proplist=comment,name,match-subdomain,type,forward-to where address-list="%[1]s"] do={:put ([:tostr ($e->"comment")] . "|" . ` +
		`[:tostr ($e->"name")] . "|" . [:tostr ($e->"match-subdomain")] . "|" . [:tostr ($e->"type")] . "|" . [:tostr ($e->"forward-to")])}`
	tmplReadList        = `:foreach e in=[/ip firewall address-list print as-value proplist=comment,address where list="%[1]s" dynamic=no] do={:put ([:tostr ($e->"comment")] . "|" . [:tostr ($e->"address")])}`
	tmplEndJobs         = `:local j [/system script job find where owner="%[4]s" type=command]; :if ([:len $j]>1) do={/system script job remove [:pick $j 0 ([:len $j]-1)]}`
	tmplImport          = `/import file-name=%[3]s verbose=no`
	tmplRemoveFile      = `:do {/file remove [find name="%[3]s"]} on-error={}`
	tmplRemoveSyncFiles = `:do {/file remove [find name~"^proxier-sync-"]} on-error={}`
)

type Entry struct {
	Name  string `json:"name"`
	Exact bool   `json:"exact,omitempty"`
}
type Block struct {
	Tag     string
	Remove  bool
	Entries []Entry
}
type Part struct {
	Tag                  string
	Remove, Continued    bool
	Part, Parts, Domains int
	Entries              []Entry
}
type File struct {
	Name    string
	Parts   []Part
	Domains int
	Body    []byte
}
type Call struct {
	Kind, File, User string
	Names            Names
}
type Check struct {
	Version, Board, Identity string
	Forwarder, Pin, Entries  int
}
type DNSEntry struct {
	Comment, Name, Type, ForwardTo string
	Subdomain                      bool
}
type ListEntry struct{ Comment, Address string }
type Op struct {
	Kind, Tag string
	Names     Names
	Entries   []Entry
}
type pattern struct {
	kind, tmpl            string
	re                    *regexp.Regexp
	list, fwd, file, user int
}

var (
	Defaults    = Names{List: "to_vpn_list", Forwarder: "vpn-doh"}
	validNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,63}$`)
	badLine     = regexp.MustCompile(`(?i)syntax error|failure|expected|no such item|does not match|bad command|invalid|not enough permissions`)
	reRemoveDNS = regexp.MustCompile(`^/ip dns static remove \[find comment="((?:[^"\\]|\\.)*)" address-list="([A-Za-z0-9._-]+)"\]$`)
	reAddDNS    = regexp.MustCompile(`^/ip dns static add name=(\S+) type=FWD match-subdomain=(yes|no) forward-to=([A-Za-z0-9._-]+) address-list=([A-Za-z0-9._-]+) comment="((?:[^"\\]|\\.)*)"$`)
	patterns    = func() (out []pattern) {
		for _, spec := range [][2]string{
			{"check", tmplCheck}, {"read-dns", tmplReadDNS}, {"read-list", tmplReadList},
			{"end-jobs", tmplEndJobs}, {"import", tmplImport}, {"remove-file", tmplRemoveFile}, {"remove-sync-files", tmplRemoveSyncFiles},
		} {
			p := pattern{kind: spec[0], tmpl: spec[1]}
			var b strings.Builder
			b.WriteByte('^')
			for group, rest := 0, spec[1]; ; {
				before, after, ok := strings.Cut(rest, "%[")
				b.WriteString(regexp.QuoteMeta(before))
				if !ok {
					break
				}
				group++
				slot := map[byte]struct {
					dst *int
					re  string
				}{'1': {&p.list, `([A-Za-z0-9._-]{1,63})`}, '2': {&p.fwd, `([A-Za-z0-9._-]{1,63})`}, '3': {&p.file, `([A-Za-z0-9._-]{1,120})`}, '4': {&p.user, `([A-Za-z0-9._-]{1,64})`}}[after[0]]
				if *slot.dst == 0 {
					*slot.dst = group
				}
				b.WriteString(slot.re)
				rest = after[3:]
			}
			b.WriteByte('$')
			p.re = regexp.MustCompile(b.String())
			out = append(out, p)
		}
		return out
	}()
)

func ImportTimeout(names int) time.Duration {
	return time.Minute + time.Duration(names)*150*time.Millisecond
}
func UploadTimeout(size int) time.Duration { return time.Minute + time.Duration(size/1024)*time.Second }
func ValidName(s string) bool              { return validNameRe.MatchString(s) }
func FileName(job string, n int) string {
	return "proxier-sync-" + job + "-" + strconv.Itoa(n) + ".rsc"
}

func Sort(e []Entry) {
	slices.SortStableFunc(e, func(a, b Entry) int {
		if a.Exact != b.Exact {
			if a.Exact {
				return 1
			}
			return -1
		}
		return strings.Compare(a.Name, b.Name)
	})
}

func EntriesHash(e []Entry) string {
	c := slices.Clone(e)
	Sort(c)
	h := sha256.New()
	for _, x := range c {
		pre := "+"
		if x.Exact {
			pre = "="
		}
		_, _ = h.Write([]byte(pre + x.Name + "\n"))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func Counts(e []Entry) (suffix, exact int) {
	for _, x := range e {
		if x.Exact {
			exact++
		} else {
			suffix++
		}
	}
	return suffix, exact
}

func KeyCommands(user, key string) string {
	return "/user group add name=" + Group + " policy=read,write,ftp,ssh\n/user add name=" + user + " group=" + Group + " password=" + RandomPassword + "\n/user ssh-keys add user=" + user + ` key="` + strings.TrimSpace(key) + `"`
}

func Quote(s string) string {
	var b strings.Builder
	for i := range len(s) {
		switch c := s[i]; {
		case c == '"' || c == '\\' || c == '$' || c == '?':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\%02X`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

func Unquote(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 == len(s) {
			b.WriteByte(s[i])
			continue
		}
		if i+2 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		b.WriteByte(s[i+1])
		i++
	}
	return b.String()
}

// ServiceBlock installs a tag's entries (ADR 0010: print as-value proplist,
// DNS static adds before address-list adds, :do { ... } on-error={}).
func ServiceBlock(n Names, tag string, entries []Entry, continued bool) []string {
	e := slices.Clone(entries)
	Sort(e)
	qtag, out := Quote(tag), []string{"{"}
	if !continued {
		out = append(out, RemovalBlock(n, tag)...)
	}
	out = append(out, `:local ours [:toarray ""]`)
	for _, x := range e {
		out = append(out, fmt.Sprintf(`:set ($ours->"%s") 1`, x.Name))
	}
	out = append(out,
		fmt.Sprintf(`:foreach e in=[/ip dns static print as-value proplist=name where address-list="%s" type=FWD] do={:if ([:typeof ($ours->($e->"name"))]!="nothing") do={/ip dns static remove ($e->".id")}}`, n.List),
		fmt.Sprintf(`:foreach e in=[/ip firewall address-list print as-value proplist=address,comment where list="%s" dynamic=no] do={:if ([:typeof ($ours->($e->"address"))]!="nothing" && [:pick [:tostr ($e->"comment")] 0 6]!="mtvpn:") do={/ip firewall address-list remove ($e->".id")}}`, n.List),
	)
	for _, x := range e {
		sub := "yes"
		if x.Exact {
			sub = "no"
		}
		out = append(out, fmt.Sprintf(`/ip dns static add name=%s type=FWD match-subdomain=%s forward-to=%s address-list=%s comment="%s"`, x.Name, sub, n.Forwarder, n.List, qtag))
	}
	for _, x := range e {
		out = append(out, fmt.Sprintf(`:do {/ip firewall address-list add list=%s address=%s comment="%s"} on-error={}`, n.List, x.Name, qtag))
	}
	return append(out, "}")
}

func RemovalBlock(n Names, tag string) []string {
	qtag := Quote(tag)
	return []string{
		fmt.Sprintf(`/ip dns static remove [find comment="%s" address-list="%s"]`, qtag, n.List),
		fmt.Sprintf(`/ip firewall address-list remove [find list="%s" comment="%s" dynamic=no]`, n.List, qtag),
	}
}

func (p Part) Last() bool { return p.Part == p.Parts }

func (p Part) Describe() string {
	tag := Quote(p.Tag)
	if p.Remove {
		return "remove " + tag
	}
	if p.Parts > 1 {
		return fmt.Sprintf("update %s (part %d/%d, +%d)", tag, p.Part, p.Parts, p.Domains)
	}
	return fmt.Sprintf("update %s (+%d)", tag, p.Domains)
}

func Files(n Names, job, header string, blocks []Block) []File {
	var files [][]Part
	var cur []Part
	used := 0
	flush := func() {
		if len(cur) > 0 {
			files, cur, used = append(files, cur), nil, 0
		}
	}
	for _, b := range blocks {
		if b.Remove {
			cur = append(cur, Part{Tag: b.Tag, Remove: true, Part: 1, Parts: 1})
			continue
		}
		e := slices.Clone(b.Entries)
		Sort(e)
		if len(e) > MaxDomains-used {
			flush()
		}
		parts := max(1, (len(e)+MaxDomains-1)/MaxDomains)
		for i := range parts {
			chunk := e[i*MaxDomains : min((i+1)*MaxDomains, len(e))]
			cur = append(cur, Part{Tag: b.Tag, Part: i + 1, Parts: parts, Continued: i > 0, Domains: len(chunk), Entries: chunk})
			used += len(chunk)
			if i < parts-1 {
				flush()
			}
		}
	}
	flush()

	out := make([]File, len(files))
	for i, parts := range files {
		f, desc := File{Name: FileName(job, i+1), Parts: parts}, make([]string, len(parts))
		for j, p := range parts {
			f.Domains += p.Domains
			desc[j] = p.Describe()
		}
		var b strings.Builder
		fmt.Fprintf(&b, "# %s · file %d/%d: %s\n", header, i+1, len(files), strings.Join(desc, ", "))
		for _, p := range parts {
			b.WriteString("# " + p.Describe() + "\n")
			ls := RemovalBlock(n, p.Tag)
			if !p.Remove {
				ls = ServiceBlock(n, p.Tag, p.Entries, p.Continued)
			}
			b.WriteString(strings.Join(ls, "\n") + "\n")
		}
		f.Body = []byte(b.String())
		out[i] = f
	}
	return out
}

// ---- Commands, parsers & script inverse -------------------------------------

func cmd(tmpl string, n Names, file, user string) string {
	if !strings.Contains(tmpl, "%[") {
		return tmpl
	}
	return fmt.Sprintf(tmpl, n.List, n.Forwarder, file, user)
}

func CmdCheck(n Names) string          { return cmd(tmplCheck, n, "", "") }
func CmdReadDNS(n Names) string        { return cmd(tmplReadDNS, n, "", "") }
func CmdReadList(n Names) string       { return cmd(tmplReadList, n, "", "") }
func CmdImport(file string) string     { return cmd(tmplImport, Names{}, file, "") }
func CmdRemoveFile(file string) string { return cmd(tmplRemoveFile, Names{}, file, "") }
func CmdEndJobs(user string) string    { return cmd(tmplEndJobs, Names{}, "", user) }
func CmdRemoveSyncFiles() string       { return tmplRemoveSyncFiles }

func Parse(c string) (Call, bool) {
	pick := func(m []string, i int) string {
		if i > 0 {
			return m[i]
		}
		return ""
	}
	for _, p := range patterns {
		if m := p.re.FindStringSubmatch(c); m != nil {
			call := Call{Kind: p.kind, Names: Names{List: pick(m, p.list), Forwarder: pick(m, p.fwd)}, File: pick(m, p.file), User: pick(m, p.user)}
			return call, cmd(p.tmpl, call.Names, call.File, call.User) == c
		}
	}
	return Call{}, false
}

func lines(out []byte) (res []string) {
	for raw := range strings.Lines(string(out)) {
		if l := strings.TrimRight(raw, "\r\n"); strings.TrimSpace(l) != "" {
			res = append(res, l)
		}
	}
	return res
}

func ParseCheck(out []byte) (c Check, err error) {
	strs := map[string]*string{"version": &c.Version, "board": &c.Board, "identity": &c.Identity}
	ints := map[string]*int{"forwarder": &c.Forwarder, "pin": &c.Pin, "entries": &c.Entries}
	seen := map[string]bool{}
	for _, l := range lines(out) {
		k, v, ok := strings.Cut(l, "|")
		if !ok {
			continue
		}
		if v = strings.TrimSpace(v); strs[k] != nil {
			*strs[k], seen[k] = v, true
		} else if p := ints[k]; p != nil {
			if *p, err = strconv.Atoi(v); err != nil {
				return Check{}, fmt.Errorf("routeros: %s is %q, not a number", k, v)
			}
			seen[k] = true
		}
	}
	for _, k := range []string{"version", "board", "forwarder", "pin", "entries"} {
		if !seen[k] {
			return Check{}, fmt.Errorf("routeros: the check printed no %s", k)
		}
	}
	return c, nil
}

func ParseDNS(out []byte) (res []DNSEntry, err error) {
	for _, l := range lines(out) {
		f := strings.Split(l, "|")
		if len(f) < 5 {
			return nil, fmt.Errorf("routeros: unexpected DNS line %q", l)
		}
		n := len(f)
		e := DNSEntry{Comment: strings.Join(f[:n-4], "|"), Name: f[n-4], Type: f[n-2], ForwardTo: f[n-1]}
		switch f[n-3] {
		case "true", "yes":
			e.Subdomain = true
		case "false", "no", "":
		default:
			return nil, fmt.Errorf("routeros: unexpected match-subdomain %q", f[n-3])
		}
		res = append(res, e)
	}
	return res, nil
}

func ParseList(out []byte) (res []ListEntry, err error) {
	for _, l := range lines(out) {
		i := strings.LastIndexByte(l, '|')
		if i < 0 {
			return nil, fmt.Errorf("routeros: unexpected address-list line %q", l)
		}
		res = append(res, ListEntry{Comment: l[:i], Address: l[i+1:]})
	}
	return res, nil
}

func noise(l string) bool {
	low := strings.ToLower(l)
	return strings.HasPrefix(low, "warning") || strings.HasPrefix(low, "** ") ||
		strings.Contains(low, "post-quantum") || strings.Contains(low, "store now, decrypt later") ||
		strings.Contains(low, "server may need to be upgraded")
}

func ScanImport(exitCode int, out []byte) error {
	var first string
	for _, l := range lines(out) {
		if l = strings.TrimSpace(l); noise(l) {
			continue
		}
		if first == "" {
			first = ": " + l
		}
		if !strings.Contains(l, Success) && badLine.MatchString(l) {
			return fmt.Errorf("import: %s", l)
		}
	}
	if exitCode != 0 {
		return fmt.Errorf("import: exit code %d%s", exitCode, first)
	}
	return nil
}

func ParseScript(body []byte) (ops []Op, err error) {
	var src []string
	for _, l := range lines(body) {
		if !strings.HasPrefix(l, "#") {
			src = append(src, l)
		}
	}
	for i := 0; i < len(src); {
		if l := src[i]; l == "{" {
			end := slices.Index(src[i:], "}")
			if end < 0 {
				return nil, fmt.Errorf("routeros: block at line %d never ends", i+1)
			}
			op, err := parseBlock(src[i : i+end+1])
			if err != nil {
				return nil, err
			}
			ops, i = append(ops, op), i+end+1
		} else if m := reRemoveDNS.FindStringSubmatch(l); m != nil {
			n, tag := Names{List: m[2]}, Unquote(m[1])
			if i+1 >= len(src) || src[i+1] != RemovalBlock(n, tag)[1] {
				return nil, fmt.Errorf("routeros: removal of %s without its address-list line", tag)
			}
			ops, i = append(ops, Op{Kind: "remove", Tag: tag, Names: n}), i+2
		} else {
			return nil, fmt.Errorf("routeros: unexpected line %q", l)
		}
	}
	return ops, nil
}

func parseBlock(ls []string) (Op, error) {
	op := Op{Kind: "continue"}
	if len(ls) > 1 {
		if m := reRemoveDNS.FindStringSubmatch(ls[1]); m != nil {
			op.Kind, op.Tag = "update", Unquote(m[1])
		}
	}
	for _, l := range ls {
		if m := reAddDNS.FindStringSubmatch(l); m != nil {
			op.Entries, op.Names = append(op.Entries, Entry{Name: m[1], Exact: m[2] == "no"}), Names{List: m[4], Forwarder: m[3]}
			if op.Tag == "" {
				op.Tag = Unquote(m[5])
			}
		}
	}
	if op.Tag == "" || len(op.Entries) == 0 {
		return Op{}, fmt.Errorf("routeros: a block without names")
	}
	if !slices.Equal(ServiceBlock(op.Names, op.Tag, op.Entries, op.Kind == "continue"), ls) {
		return Op{}, fmt.Errorf("routeros: block of %s isn't one Proxier writes", op.Tag)
	}
	return op, nil
}
