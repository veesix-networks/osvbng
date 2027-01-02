// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

// Package cli is the osvbng command: a gNMI and mi client of the CP that
// renders what the CP answers and computes nothing (ADR 0044 point 10,
// OS-37; context/design/operational-state.md "The CLI"). show reads
// with a Get and lays the answer out against the schema built into the
// binary, a table for a list and a tree for anything else, so a new
// module's lists render with no code here; the views and the verbs are
// data. The configuration verbs (configure.go) are the mi service's
// transaction RPCs one to one (ADR 0019), the candidate held in the CP
// under the connection's principal.
package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	gpb "github.com/openconfig/gnmi/proto/gnmi"

	miv1 "github.com/veesix-networks/osvbng/gen/mi/v1"
	"github.com/veesix-networks/osvbng/internal/cp/config"
)

// callTimeout bounds a show or an action. A show of a list reads its
// first rows in a page's time whatever the list holds (show.go,
// showRows); with -all it streams every page, and the whole
// subscribers list at 50,000 sessions took 12.5 s on hardware when it
// was read in one Get (context/design/cli-grammar.md "What a show
// costs today"). An action answers in milliseconds.
const callTimeout = 60 * time.Second

const usage = `usage: osvbng [-addr host:port] [-ca file] [-server-name name] [-token-file file | -user name] [-cert file -key file] <command>

  show <words>                      the state the words name: a table for a list, else a tree
  show <list> [-where <leaf> <value>] [-all]
                                    a list prints its first 1000 rows and says how many it holds;
                                    -where keeps the rows whose leaf is the value (olt1) or begins
                                    with it (olt*), -all prints every row
  show <view> [-over <time>]        a view: %s
                                    -over 10s: its counters' rise in that time
  show osvbng-show:/<show>[user-plane=<name>]
                                    a user plane's show, as its driver answers
  watch <path>                      stream the changes under the path
  clear subscriber <id> [-m text]   end the session (Admin Reset)
  clear circuit <id> [-m text]      end every session on the circuit and release its bindings
  announce <group> [-m text]        re-announce the group's gateways from its active members
  nat reverse <address> <port>      the subscriber behind an outside address and port (rfc7422)
  request <words> <action> [<input> <value>]... [-m text]
                                    run any action of the model on the node the words name;
                                    request <words> ? lists the actions and their input
  configure                         open a candidate configuration (a copy of running)
  set <words> <value>               set a leaf in the candidate, add one value to a leaf that holds
                                    several, or merge a node's JSON document; with no value after a
                                    list entry, make the entry
  delete <words> [value]            remove the node from the candidate, or the one value of a leaf
                                    that holds several
  show|set|delete <words> ?         what may come next, and what it is
  diff                              the candidate's changes against running, with their impact
  commit [-m text] [-acknowledge class]...
                                    make the candidate running; a disruptive class must be acknowledged
  discard                           drop the candidate
  install --bundle <bundle> [--answers <file>]
                                    install a release on this Debian host, as root ("osvbng install"
                                    says more)
  update plan|apply|rollback|status
                                    update this host from a release bundle, as root on a host
                                    installed from the packages ("osvbng update" lists them)
  host prepare|check --cpus <list>  keep the kernel's own work off a user plane's CPUs, on any host
                                    it runs on, and say what a running kernel lacks ("osvbng host"
                                    says more)
  support-capture [-log <file>]... [-subscriber <id>] [-times 3] [-every 10s] <file>
                                    write what someone who helps you needs to one file, with no secret
                                    and no subscriber but one you name; nothing is sent
  pack install [-site] <file>       keep a pack of aliases, shorter words of your own for the model's;
  pack list | show <name> | remove <name>
                                    the installed packs, one pack's aliases, and removing one
  help                              this text

<words> are the names down the model, a list entry by its key after the
list's name: set network-instances network-instance default interfaces
interface lo-subs mtu 1400. A datastore path in their place, which
begins with a slash, is read as it always was.

With no -ca, an address on loopback is the CP's plaintext dev listener,
no credentials; anything else is TLS. -token-file sends a bearer token;
-user sends the username alone, which the CP accepts only behind a
client certificate (-cert and -key) it verified.
`

// Run is the command: flags, then the verb and its arguments. The exit
// code is 0, 1 for a refusal or an error, 2 for a usage error.
func Run(ctx context.Context, s *config.Schema, args []string, stdout, stderr io.Writer) int {
	return RunLazy(ctx, func() (*config.Schema, error) { return s, nil }, args, stdout, stderr)
}

// RunLazy is Run with the schema loaded only by a command that needs
// it. Building it from the modules is most of what the CLI does before
// it acts (29 ms on a fast machine, 95 on the lab's hardware), and a
// show of a list the CP sends as cells needs none of it (cells.go).
func RunLazy(ctx context.Context, load func() (*config.Schema, error), args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("osvbng", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var c Conn
	fs.StringVar(&c.Addr, "addr", "127.0.0.1:9339", "the CP's gNMI listener")
	fs.StringVar(&c.CA, "ca", "", "PEM file to verify the CP's certificate against (TLS)")
	fs.StringVar(&c.ServerName, "server-name", "", "the name the CP's certificate is checked for")
	fs.StringVar(&c.TokenFile, "token-file", "", "file holding the bearer token")
	fs.StringVar(&c.User, "user", "", "the username, sent alone (needs a client certificate)")
	fs.StringVar(&c.Cert, "cert", "", "PEM file holding the client certificate")
	fs.StringVar(&c.Key, "key", "", "PEM file holding the client certificate's key")
	fs.Usage = func() { fmt.Fprintf(stderr, usage, usageViews()) }
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cmd, err := parse(fs.Args())
	if err != nil {
		fmt.Fprintln(stderr, "osvbng:", err)
		fs.Usage()
		return 2
	}
	switch {
	case cmd.listViews:
		fmt.Fprintln(stdout, usageViews())
		return 0
	case cmd.name == "help":
		fmt.Fprintf(stdout, usage, usageViews())
		return 0
	}
	// A show of one list is asked of the CP as cells first: answered,
	// it is printed and the schema never loaded. Anything else about
	// it (a list the CP does not page, no list at all, a refusal, a CP
	// that cannot be reached) is the show below's to answer or report.
	if path, columns, ok := cellsAsk(cmd); ok {
		if conn, err := c.Dial(); err == nil {
			cellsCtx, cancel := context.WithTimeout(ctx, callTimeout)
			done, err := showCells(cellsCtx, miv1.NewManagementServiceClient(conn), path, columns, cmd.rows, stdout)
			cancel()
			conn.Close()
			if done && err != nil {
				fmt.Fprintln(stderr, "osvbng:", errorText(err))
				return 1
			}
			if done {
				return 0
			}
		}
	}
	s, err := load()
	if err != nil { // covskip: the modules are compiled in and the builtin package tests their load
		fmt.Fprintln(stderr, "osvbng:", err)
		return 1
	}
	switch {
	case cmd.name == "pack":
		if err := runPack(s, cmd.args, stdout); err != nil {
			fmt.Fprintln(stderr, "osvbng:", err)
			return 1
		}
		return 0
	}
	// A command given as words may begin with an alias of an installed
	// pack (pack.go), which is replaced by what it stands for before
	// anything else reads the words. Packs that cannot all be used, a
	// file that no longer fits the model or two that give one word, stop
	// every such command with the reason: nothing is chosen for the
	// operator. Commands that take no words (diff, commit, discard, a
	// path) are untouched, so an open candidate is never stranded.
	if cmd.words != nil {
		packs, err := installed(s)
		var aliases map[string]alias
		if err == nil {
			aliases, err = aliasesOf(packs)
		}
		if err != nil {
			fmt.Fprintln(stderr, "osvbng:", err)
			return 1
		}
		top := len(cmd.words) == 0
		words, need, err := expandAlias(aliases, cmd.words)
		switch {
		case err != nil && cmd.ask && need != nil:
			fmt.Fprintf(stdout, "<%s>  the %s of alias %s (pack %s), which stands for: %s\n", need.args[len(cmd.words)-1], need.args[len(cmd.words)-1], need.word, need.pack, strings.Join(need.to, " "))
			return 0
		case err != nil:
			fmt.Fprintln(stderr, "osvbng:", err)
			return 1
		}
		cmd.words = words
		if cmd.ask {
			if err := ask(s, cmd.name, cmd.words, stdout); err != nil {
				fmt.Fprintln(stderr, "osvbng:", err)
				return 1
			}
			if top {
				askAliases(aliases, stdout)
			}
			return 0
		}
	}
	// A request's words become its action and input here, for the same
	// reason: what the schema refuses is refused before the call.
	var req request
	if cmd.name == "request" {
		var err error
		if req, err = requestTarget(s, nil, cmd.words, cmd.message); err != nil {
			fmt.Fprintln(stderr, "osvbng:", err)
			return 1
		}
		cmd.words = nil
	}
	// The grammar's words become the path and the value the verb has
	// always taken, before anything is dialled: a word the schema does
	// not have is refused here, as a path it does not have is.
	if cmd.words != nil {
		if err := cmd.fromWords(s); err != nil {
			fmt.Fprintln(stderr, "osvbng:", err)
			return 1
		}
	}
	conn, err := c.Dial()
	if err != nil {
		fmt.Fprintln(stderr, "osvbng:", err)
		return 1
	}
	defer conn.Close()
	if cmd.name != "watch" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, callTimeout+time.Duration(cmd.capture.times)*(cmd.capture.every+callTimeout/6))
		defer cancel()
	}
	mi := miv1.NewManagementServiceClient(conn)
	switch cmd.name {
	case "show":
		err = show(ctx, gpb.NewGNMIClient(conn), mi, s, cmd.arg, cmd.over, cmd.rows, stdout)
	case "support-capture":
		err = capture(ctx, gpb.NewGNMIClient(conn), s, cmd.capture, stdout)
	case "watch":
		err = watch(ctx, gpb.NewGNMIClient(conn), s, cmd.arg, stdout)
	case "configure":
		err = configure(ctx, mi, stdout)
	case "set":
		err = set(ctx, mi, s, cmd.arg, cmd.value, stdout)
	case "delete":
		err = del(ctx, mi, s, cmd.arg, stdout)
	case "diff":
		err = diff(ctx, mi, stdout)
	case "commit":
		err = commit(ctx, mi, cmd.message, cmd.acknowledge, stdout)
	case "discard":
		err = discard(ctx, mi, stdout)
	case "request":
		err = runRequest(ctx, mi, s, req, stdout)
	default:
		err = invoke(ctx, mi, s, cmd.verb, cmd.args, cmd.message, stdout)
	}
	if err != nil {
		fmt.Fprintln(stderr, "osvbng:", errorText(err))
		return 1
	}
	return 0
}

type command struct {
	name  string // show, watch, help, a configuration verb, or action
	arg   string
	value string
	// words is the argument as the grammar's words (grammar.go) where
	// arg is a datastore path; ask is a last word of `?`, which prints
	// what may follow the words and sends nothing.
	words       []string
	ask         bool
	args        []string // an action's arguments: the entry's key or the input leaves
	verb        verb
	message     string
	acknowledge []string
	listViews   bool
	over        time.Duration // a view's counters over this long
	rows        rowsAsk       // a show's -where and -all
	capture     captureAsk
}

// pathForm reports an argument written as a datastore path, the form
// the CLI has always taken and scripts use (ADR 0121 point 2): it
// begins with a slash, or names an origin before one (osvbng-show:/).
// Anything else is the grammar's words.
func pathForm(arg string) bool {
	return strings.HasPrefix(arg, "/") || strings.Contains(arg, ":/")
}

// isView reports a show of a view by its name, one word looked up
// before the grammar: `show user-planes` is the view, `show
// user-planes user-plane up-1` the entry.
func isView(words []string) bool {
	if len(words) != 1 {
		return false
	}
	_, ok := views[words[0]]
	return ok
}

// repeatable collects a flag given more than once.
type repeatable []string

func (r *repeatable) String() string     { return strings.Join(*r, ",") }
func (r *repeatable) Set(v string) error { *r = append(*r, v); return nil }

// parse reads the verb and its arguments; an action's -m follows its
// argument, commit's flags follow the verb.
func parse(args []string) (command, error) {
	if len(args) == 0 {
		return command{}, fmt.Errorf("no command")
	}
	if n := len(args); n > 1 && args[n-1] == "?" {
		switch args[0] {
		case "show", "set", "delete", "request":
			return command{name: args[0], words: args[1 : n-1], ask: true}, nil
		}
	}
	if args[0] == "request" {
		// -m and its text may stand anywhere after the action; they
		// are the audit message, not one of the input's pairs.
		c := command{name: "request", words: []string{}}
		for i := 1; i < len(args); i++ {
			if args[i] == "-m" {
				if i+1 == len(args) {
					return command{}, fmt.Errorf("-m needs its text")
				}
				c.message = args[i+1]
				i++
				continue
			}
			c.words = append(c.words, args[i])
		}
		return c, nil
	}
	switch args[0] {
	case "show", "watch":
		if len(args) == 1 && args[0] == "show" {
			return command{listViews: true}, nil
		}
		if args[0] == "show" {
			// The flags may stand anywhere after the verb; what is left
			// is the view, the words or the path.
			c := command{name: "show"}
			var rest []string
			for i := 1; i < len(args); i++ {
				switch args[i] {
				case "-all":
					c.rows.all = true
				case "-where":
					if i+2 >= len(args) {
						return command{}, fmt.Errorf("-where takes a leaf and a value, as -where circuit olt1")
					}
					c.rows.leaf, c.rows.value = args[i+1], args[i+2]
					i += 2
				case "-over":
					var err error
					if i+1 < len(args) {
						c.over, err = time.ParseDuration(args[i+1])
					}
					if i+1 >= len(args) || err != nil || c.over <= 0 || c.over > callTimeout/2 {
						return command{}, fmt.Errorf("-over takes a time of up to %s, as 10s", callTimeout/2)
					}
					i++
				default:
					rest = append(rest, args[i])
				}
			}
			switch {
			case len(rest) == 0:
				return command{}, fmt.Errorf("show takes a view, words or a path")
			case c.over > 0 && !isView(rest):
				return command{}, fmt.Errorf("-over takes a view: %s", usageViews())
			case !pathForm(rest[0]) && !isView(rest):
				c.words = rest
				return c, nil
			case len(rest) != 1:
				return command{}, fmt.Errorf("show takes one path")
			}
			c.arg = rest[0]
			return c, nil
		}
		if len(args) != 2 {
			return command{}, fmt.Errorf("%s takes one path", args[0])
		}
		return command{name: args[0], arg: args[1]}, nil
	case "support-capture":
		ask := captureAsk{}
		fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		fs.Var((*repeatable)(&ask.logs), "log", "")
		fs.StringVar(&ask.subscriber, "subscriber", "", "")
		fs.IntVar(&ask.times, "times", 3, "")
		fs.DurationVar(&ask.every, "every", 10*time.Second, "")
		if err := fs.Parse(args[1:]); err != nil {
			return command{}, fmt.Errorf("support-capture: %w", err)
		}
		if fs.NArg() != 1 || ask.times < 1 || ask.every < 0 {
			return command{}, fmt.Errorf("support-capture takes the file to write, after its flags")
		}
		ask.file = fs.Arg(0)
		return command{name: args[0], capture: ask}, nil
	case "pack":
		return command{name: "pack", args: args[1:]}, nil
	case "help", "configure", "diff", "discard":
		if len(args) != 1 {
			return command{}, fmt.Errorf("%s takes no argument", args[0])
		}
		return command{name: args[0]}, nil
	case "set":
		if len(args) > 1 && !pathForm(args[1]) {
			return command{name: "set", words: args[1:]}, nil
		}
		if len(args) != 3 {
			return command{}, fmt.Errorf("set takes a path and a value")
		}
		return command{name: "set", arg: args[1], value: args[2]}, nil
	case "delete":
		if len(args) > 1 && !pathForm(args[1]) {
			return command{name: "delete", words: args[1:]}, nil
		}
		if len(args) != 2 {
			return command{}, fmt.Errorf("delete takes one path")
		}
		return command{name: "delete", arg: args[1]}, nil
	case "commit":
		fs := flag.NewFlagSet("commit", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		msg := fs.String("m", "", "")
		var ack repeatable
		fs.Var(&ack, "acknowledge", "")
		if err := fs.Parse(args[1:]); err != nil {
			return command{}, err
		}
		if fs.NArg() > 0 {
			return command{}, fmt.Errorf("unexpected %q", fs.Arg(0))
		}
		return command{name: "commit", message: *msg, acknowledge: ack}, nil
	}
	for _, v := range verbs {
		n := 1
		if v.words[1] != "" {
			if len(args) < 2 || args[1] != v.words[1] {
				continue
			}
			n = 2
		}
		if args[0] != v.words[0] {
			continue
		}
		want := v.nargs()
		if len(args) < n+want {
			if v.key != "" {
				return command{}, fmt.Errorf("%s needs its %s", args[0], v.key)
			}
			return command{}, fmt.Errorf("%s %s needs %s", v.words[0], v.words[1], strings.Join(v.inputs, " and "))
		}
		fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		msg := fs.String("m", "", "")
		if err := fs.Parse(args[n+want:]); err != nil {
			return command{}, err
		}
		if fs.NArg() > 0 {
			return command{}, fmt.Errorf("unexpected %q", fs.Arg(0))
		}
		return command{name: "action", args: args[n : n+want], verb: v, message: *msg}, nil
	}
	return command{}, fmt.Errorf("unknown command %q", args[0])
}
