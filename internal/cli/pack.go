// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// CLI packs (ADR 0121's fourth amendment; context/design/cli-grammar.md,
// "Packs"). The grammar is the model's and is not edited to be shorter:
// what an engineer would rather type is theirs to define, and a pack is
// a file of such names that can be installed, kept and passed on.
//
// An alias stands for words after a verb and for nothing else:
//
//	alias interface {name} = network-instances network-instance default interfaces interface {name}
//
// makes `set interface lo-subs mtu 1400` the command `set
// network-instances network-instance default interfaces interface
// lo-subs mtu 1400`. It is expanded before the grammar reads the
// words, so the typing of values, every refusal, `?` and the path the
// CLI prints are the native ones, and neither the resolver nor the CP
// knows a pack exists. A pack is written by somebody else, so an alias
// can never be a verb or hide one: the worst a pack can do is name
// another node, and the command says which node it acted on.

// alias is one name of a pack: the word typed, the arguments that
// follow it and the words it stands for, the arguments among them.
type alias struct {
	word string
	args []string
	to   []string
	pack string
}

// pack is one installed file.
type pack struct {
	name        string
	description string
	aliases     []alias
	file        string
}

var (
	packName  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	aliasWord = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	aliasArg  = regexp.MustCompile(`^\{([a-z][a-z0-9-]*)\}$`)
)

// parsePack reads a pack's text: `name`, `description`, and an `alias`
// a line; blank lines and lines that begin with # are skipped.
func parsePack(text string) (pack, error) {
	var p pack
	seen := map[string]bool{}
	for n, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, rest, _ := strings.Cut(line, " ")
		rest = strings.TrimSpace(rest)
		fail := func(format string, a ...any) (pack, error) {
			return pack{}, fmt.Errorf("line %d: %s", n+1, fmt.Sprintf(format, a...))
		}
		switch key {
		case "name":
			if !packName.MatchString(rest) {
				return fail("a pack's name is lower-case letters, digits and hyphens, not %q", rest)
			}
			p.name = rest
		case "description":
			p.description = rest
		case "alias":
			left, right, ok := strings.Cut(rest, "=")
			lw, rw := strings.Fields(left), strings.Fields(right)
			if !ok || len(lw) == 0 || len(rw) == 0 {
				return fail("an alias is `alias <word> [{argument}...] = <words>`")
			}
			a := alias{word: lw[0], to: rw}
			if !aliasWord.MatchString(a.word) {
				return fail("an alias is one word of lower-case letters, digits and hyphens, not %q", a.word)
			}
			if seen[a.word] {
				return fail("alias %s is defined twice", a.word)
			}
			seen[a.word] = true
			declared := map[string]bool{}
			for _, w := range lw[1:] {
				m := aliasArg.FindStringSubmatch(w)
				if m == nil || declared[m[1]] {
					return fail("after alias %s come its arguments, each once as {name}, not %q", a.word, w)
				}
				declared[m[1]] = true
				a.args = append(a.args, m[1])
			}
			used := map[string]bool{}
			for _, w := range rw {
				if m := aliasArg.FindStringSubmatch(w); m != nil {
					if !declared[m[1]] {
						return fail("alias %s stands for {%s}, which it does not take", a.word, m[1])
					}
					used[m[1]] = true
				}
			}
			for _, arg := range a.args {
				if !used[arg] {
					return fail("alias %s takes {%s} and does not use it", a.word, arg)
				}
			}
			p.aliases = append(p.aliases, a)
		default:
			return fail("%q is not name, description or alias", key)
		}
	}
	if p.name == "" {
		return pack{}, fmt.Errorf("the pack has no name line")
	}
	if len(p.aliases) == 0 {
		return pack{}, fmt.Errorf("pack %s defines no alias", p.name)
	}
	for i := range p.aliases {
		p.aliases[i].pack = p.name
	}
	return p, nil
}

// reserved is the words an alias may not be: a verb or a command of
// the CLI, so that no pack changes what a command does.
var reserved = map[string]bool{
	"show": true, "watch": true, "set": true, "delete": true, "request": true, "configure": true,
	"diff": true, "commit": true, "discard": true, "clear": true, "announce": true, "nat": true,
	"help": true, "pack": true, "install": true, "update": true, "host": true, "edit": true, "up": true, "top": true,
}

// check holds a pack to the model it is installed against: no alias is
// a verb, a view or a word the top of the model already has, and what
// each stands for names a node of the schema, to write, to show or to
// ask an action of.
func (p pack) check(s *config.Schema) error {
	writes, _ := offers(s, nil, false)
	shows, _ := offers(s, nil, true)
	for _, a := range p.aliases {
		_, view := views[a.word]
		_, w := writes[a.word]
		_, sh := shows[a.word]
		switch {
		case reserved[a.word]:
			return fmt.Errorf("pack %s: alias %s is a command of the CLI", p.name, a.word)
		case view:
			return fmt.Errorf("pack %s: alias %s is a view of show", p.name, a.word)
		case w || sh:
			return fmt.Errorf("pack %s: alias %s is a word the model has at its top", p.name, a.word)
		}
		words := a.expansion(a.args)
		var firstErr error
		ok := false
		for _, show := range []bool{false, true} {
			r, err := resolve(s, nil, show, words)
			if err == nil && len(r.rest) == 0 {
				ok = true
				break
			}
			if firstErr == nil && err != nil {
				firstErr = err
			}
		}
		if !ok {
			if firstErr == nil {
				firstErr = fmt.Errorf("it ends at a leaf's value")
			}
			return fmt.Errorf("pack %s: alias %s stands for %q, which the model does not have: %v", p.name, a.word, strings.Join(a.to, " "), firstErr)
		}
	}
	return nil
}

// expansion is what the alias stands for with its arguments given.
func (a alias) expansion(values []string) []string {
	by := map[string]string{}
	for i, name := range a.args {
		by[name] = values[i]
	}
	out := make([]string, 0, len(a.to))
	for _, w := range a.to {
		if m := aliasArg.FindStringSubmatch(w); m != nil {
			out = append(out, by[m[1]])
			continue
		}
		out = append(out, w)
	}
	return out
}

func (a alias) usage() string {
	parts := []string{a.word}
	for _, arg := range a.args {
		parts = append(parts, "<"+arg+">")
	}
	return strings.Join(parts, " ")
}

// packDirs is where packs are kept: the site's, for everyone on the
// machine, and the user's. OSVBNG_PACKS names the user's directory
// where a home directory is not the place, a container with a mounted
// one among them.
func packDirs() (site, user string) {
	site = "/etc/osvbng/packs"
	if dir := os.Getenv("OSVBNG_PACKS"); dir != "" {
		return site, dir
	}
	if base, err := os.UserConfigDir(); err == nil {
		user = filepath.Join(base, "osvbng", "packs")
	}
	return site, user
}

// installed reads every pack of both directories. A file that does not
// parse, or no longer fits the model, is an error naming it: a pack is
// kept whole or not used.
func installed(s *config.Schema) ([]pack, error) {
	site, user := packDirs()
	var out []pack
	for _, dir := range []string{site, user} {
		if dir == "" {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*.pack"))
		sort.Strings(files)
		for _, f := range files {
			text, err := os.ReadFile(f)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", f, err)
			}
			p, err := parsePack(string(text))
			if err != nil {
				return nil, fmt.Errorf("%s: %v", f, err)
			}
			if err := p.check(s); err != nil {
				return nil, fmt.Errorf("%s: %v", f, err)
			}
			p.file = f
			out = append(out, p)
		}
	}
	return out, nil
}

// aliasesOf is every alias of the installed packs by its word. Two
// packs that give one word are an error naming both: nothing chooses
// between them, the operator removes one.
func aliasesOf(packs []pack) (map[string]alias, error) {
	out := map[string]alias{}
	names := map[string]string{}
	for _, p := range packs {
		if other, ok := names[p.name]; ok {
			return nil, fmt.Errorf("two installed packs are named %s (%s and %s): remove one", p.name, other, p.file)
		}
		names[p.name] = p.file
		for _, a := range p.aliases {
			if have, ok := out[a.word]; ok {
				return nil, fmt.Errorf("packs %s and %s both define alias %s: remove one of them (osvbng pack remove <name>)", have.pack, p.name, a.word)
			}
			out[a.word] = a
		}
	}
	return out, nil
}

// expandAlias replaces a first word that is an alias, and the
// arguments after it, by what the alias stands for. Only the first
// word is looked at: further down, a word may be a list entry's key,
// which is anything. need is set when the words end before the
// alias's arguments do, for `?` to say what comes next.
func expandAlias(aliases map[string]alias, words []string) (out []string, need *alias, err error) {
	if len(words) == 0 {
		return words, nil, nil
	}
	a, ok := aliases[words[0]]
	if !ok {
		return words, nil, nil
	}
	given := words[1:]
	if len(given) < len(a.args) {
		return nil, &a, fmt.Errorf("%s (pack %s) needs %s", a.usage(), a.pack, strings.Join(a.args[len(given):], " and "))
	}
	return append(a.expansion(given[:len(a.args)]), given[len(a.args):]...), nil, nil
}

// runPack is `osvbng pack`: list, show, install and remove.
func runPack(s *config.Schema, args []string, w io.Writer) error {
	if len(args) == 0 {
		args = []string{"list"}
	}
	site, user := packDirs()
	switch args[0] {
	case "list":
		if len(args) != 1 {
			return fmt.Errorf("pack list takes no argument")
		}
		packs, err := installed(s)
		if err != nil {
			return err
		}
		if _, err := aliasesOf(packs); err != nil {
			return err
		}
		rows := [][]string{{"name", "aliases", "file", "description"}}
		for _, p := range packs {
			rows = append(rows, []string{p.name, fmt.Sprint(len(p.aliases)), p.file, orDash(p.description)})
		}
		writeColumns(w, rows)
		return nil
	case "show":
		if len(args) != 2 {
			return fmt.Errorf("pack show takes a pack's name")
		}
		packs, err := installed(s)
		if err != nil {
			return err
		}
		for _, p := range packs {
			if p.name != args[1] {
				continue
			}
			rows := [][]string{{"alias", "stands for"}}
			for _, a := range p.aliases {
				rows = append(rows, []string{a.usage(), strings.Join(a.to, " ")})
			}
			writeColumns(w, rows)
			return nil
		}
		return fmt.Errorf("no pack named %s is installed", args[1])
	case "install":
		dir := user
		rest := args[1:]
		if len(rest) > 0 && rest[0] == "-site" {
			dir, rest = site, rest[1:]
		}
		if len(rest) != 1 {
			return fmt.Errorf("pack install takes a pack's file (after -site for everyone on this machine)")
		}
		if dir == "" {
			return fmt.Errorf("no directory to keep packs in: set OSVBNG_PACKS")
		}
		text, err := os.ReadFile(rest[0])
		if err != nil {
			return err
		}
		p, err := parsePack(string(text))
		if err != nil {
			return fmt.Errorf("%s: %v", rest[0], err)
		}
		if err := p.check(s); err != nil {
			return err
		}
		// Against what is already installed, less an earlier copy of
		// this pack in the same place, which the install replaces.
		p.file = filepath.Join(dir, p.name+".pack")
		have, err := installed(s)
		if err != nil {
			return err
		}
		all := []pack{p}
		for _, other := range have {
			if other.file != p.file {
				all = append(all, other)
			}
		}
		if _, err := aliasesOf(all); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p.file, text, 0o644); err != nil {
			return err
		}
		fmt.Fprintf(w, "installed pack %s: %d aliases, %s\n", p.name, len(p.aliases), p.file)
		return nil
	case "remove":
		if len(args) != 2 || !packName.MatchString(args[1]) {
			return fmt.Errorf("pack remove takes a pack's name")
		}
		removed := false
		for _, dir := range []string{user, site} {
			if dir == "" {
				continue
			}
			f := filepath.Join(dir, args[1]+".pack")
			if _, err := os.Stat(f); err != nil {
				continue
			}
			if err := os.Remove(f); err != nil {
				return err
			}
			fmt.Fprintf(w, "removed pack %s: %s\n", args[1], f)
			removed = true
		}
		if !removed {
			return fmt.Errorf("no pack named %s is installed", args[1])
		}
		return nil
	}
	return fmt.Errorf("pack takes list, show <name>, install [-site] <file> or remove <name>, not %q", args[0])
}

// askAliases lists the installed aliases after what the model offers
// at the top, each with its pack and what it stands for.
func askAliases(aliases map[string]alias, w io.Writer) {
	words := make([]string, 0, len(aliases))
	for word := range aliases {
		words = append(words, word)
	}
	sort.Strings(words)
	rows := [][]string{}
	for _, word := range words {
		a := aliases[word]
		rows = append(rows, []string{a.usage(), "alias (pack " + a.pack + ")", strings.Join(a.to, " ")})
	}
	if len(rows) > 0 {
		writeColumns(w, rows)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// writeColumns prints rows in columns two spaces apart, as show's
// tables are.
func writeColumns(w io.Writer, rows [][]string) {
	width := make([]int, len(rows[0]))
	for _, r := range rows {
		for i, c := range r {
			if len(c) > width[i] {
				width[i] = len(c)
			}
		}
	}
	for _, r := range rows {
		var b strings.Builder
		for i, c := range r {
			if i == len(r)-1 {
				b.WriteString(c)
				break
			}
			fmt.Fprintf(&b, "%-*s  ", width[i], c)
		}
		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}
