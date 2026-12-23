// Package cli is the command line of Nops (docs/cli.md): every command of the
// nops binary except "serve", which main runs. Most are a client of the API:
// they read the URL and the token from their flags or from the environment,
// call the API of docs/api.md, and print text, or the API's own JSON with
// -json. An offline command needs neither.
package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/music-gang/nops/internal/version"
)

// Variables are the environment variables the client reads. The server refuses
// to start with a variable that was removed, so none of those may take one of
// these names (a test in internal/config keeps it so).
var Variables = []string{"NOPS_ADDR", "NOPS_TOKEN", "NOPS_TOKEN_FILE", "NOPS_NAMESPACE"}

// Exit codes of Run.
const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2
)

// usageError is a mistake in how the command was called, as opposed to a
// request that failed.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usageErrorf(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// errAborted is the answer "no" to a question.
var errAborted = errors.New("aborted: nothing was changed")

// call is one command being run.
type call struct {
	ctx         context.Context
	client      *client
	arg         string // the first argument: a deployment ID, a job ID, a name
	args        []string
	namespace   string
	asJSON, yes bool
	reason      string
	all         bool // -all: every job, no job argument
	flags       aclFlags
	list        listArgs // the flags of a list
	plan        planFlags
	in          *bufio.Reader
	stdin       io.Reader
	getenv      func(string) string
	addr        string // the -addr of a command that builds its own client
	out, errOut io.Writer
	server      Server
	table       []command // every command: the completion lists them, and the table lists the completion
}

type command struct {
	name string // one word, or up to three ("secret generate", "acl token create")
	arg  string // the placeholders of the arguments it takes, such as "", "<id>", "<job>" or "<name> <file>"
	help string
	yes  bool // takes -yes
	why  bool // takes -reason
	all  bool // takes -all, which stands for every job and replaces the argument
	// flags adds the flags that only this command takes.
	flags func(fs *flag.FlagSet, k *call)
	// offline runs without the API: no -addr, no token and no -json.
	offline bool
	// own builds its own client, from the session nops login saved: it gets
	// none of the shared flags, and adds -addr itself when it needs one.
	own bool
	run func(*call) error
}

// takesJob is whether the command names a job, and so takes -namespace.
func (c command) takesJob() bool { return c.arg == "<job>" }

// Server is what the commands take from internal/config, which main gives
// them: the tests of internal/config import this package.
type Server struct {
	// Flags is the flags of "nops serve": the completion offers them. It may
	// be nil.
	Flags *flag.FlagSet
	// Validate checks a -config file for nops config validate.
	Validate func(file string) error
}

// Run runs the command in args (the arguments after the program name) and
// returns the exit code. getenv reads the environment; stdin answers the
// question of approve and deploy-now.
func Run(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, server Server) int {
	if len(args) == 0 {
		usage(stderr)
		return exitUsage
	}
	switch name := args[0]; {
	case name == "-version" || name == "--version":
		fmt.Fprintln(stdout, version.String())
		return exitOK
	case name == "-h" || name == "-help" || name == "--help" || name == "help":
		usage(stdout)
		return exitOK
	case strings.HasPrefix(name, "-"):
		fmt.Fprintf(stderr, "nops: unknown flag %s: the flags of the server go after \"nops serve\"\n", name)
		return exitUsage
	}
	cmd, rest := find(args)
	if cmd == nil {
		for n := min(len(args), 2); n > 0; n-- {
			if subs := subcommands(args[:n]); len(subs) > 0 {
				fmt.Fprintf(stderr, "nops: %s takes a subcommand: %s\n", strings.Join(args[:n], " "), strings.Join(subs, ", "))
				return exitUsage
			}
		}
		fmt.Fprintf(stderr, "nops: unknown command %q\n\n", args[0])
		usage(stderr)
		return exitUsage
	}

	err := cmd.exec(ctx, rest, getenv, stdin, stdout, stderr, server)
	var ue usageError
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return exitOK
	case errors.As(err, &ue):
		fmt.Fprintf(stderr, "nops %s: %v\n", cmd.name, err)
		return exitUsage
	default:
		fmt.Fprintf(stderr, "nops %s: %v\n", cmd.name, err)
		return exitError
	}
}

// flagSet is the flags of the command, with the ones every command of its
// kind takes.
func (c *command) flagSet(k *call, s *settings, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("nops "+c.name, flag.ContinueOnError)
	fs.SetOutput(out)
	if !c.offline && !c.own {
		fs.StringVar(&s.addr, "addr", "", "URL of Nops (NOPS_ADDR)")
		fs.StringVar(&s.tokenFile, "token-file", "", "`file` holding the API token (NOPS_TOKEN_FILE, or NOPS_TOKEN)")
		fs.BoolVar(&k.asJSON, "json", false, "print the answer of the API as JSON")
	}
	if c.takesJob() {
		fs.StringVar(&s.namespace, "namespace", "", `namespace of the job (NOPS_NAMESPACE, default "default")`)
	}
	if c.yes {
		fs.BoolVar(&k.yes, "yes", false, "do not ask for confirmation")
	}
	if c.why {
		fs.StringVar(&k.reason, "reason", "", "why, up to 500 bytes")
	}
	if c.all {
		fs.BoolVar(&k.all, "all", false, "every job, instead of the one named")
	}
	if c.flags != nil {
		c.flags(fs, k)
	}
	return fs
}

func (c *command) exec(ctx context.Context, args []string, getenv func(string) string, stdin io.Reader, stdout, stderr io.Writer, server Server) error {
	var s settings
	k := &call{ctx: ctx, in: bufio.NewReader(stdin), stdin: stdin, getenv: getenv, out: stdout, errOut: stderr, server: server, table: commands}
	fs := c.flagSet(k, &s, stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage: nops %s [flags]%s\n\n%s\n\n", c.name, strings.TrimRight(" "+c.arg, " "), c.help)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{"see nops " + c.name + " -h"}
	}
	want := len(strings.Fields(c.arg))
	if k.all {
		want = 0
	}
	if fs.NArg() != want {
		hint := ""
		for _, a := range fs.Args() {
			if strings.HasPrefix(a, "-") {
				hint = ": put the flags before the argument"
			}
		}
		if k.all {
			return usageErrorf("-all takes no job: it is every job%s", hint)
		}
		if want == 0 {
			return usageErrorf("takes no argument%s", hint)
		}
		if want == 1 {
			return usageErrorf("takes one argument, %s%s", c.arg, hint)
		}
		return usageErrorf("takes %d arguments, %s%s", want, c.arg, hint)
	}
	k.args = fs.Args()
	if want > 0 {
		k.arg = k.args[0]
	}
	k.namespace = first(s.namespace, getenv("NOPS_NAMESPACE"), "default")

	if !c.offline && !c.own {
		cl, err := newClient(s, getenv)
		if err != nil {
			return err
		}
		k.client = cl
	}
	return c.run(k)
}

// find is the command args start with, matched on its words, and the arguments
// after them.
func find(args []string) (*command, []string) {
	for i := range commands {
		words := strings.Fields(commands[i].name)
		if len(args) >= len(words) && strings.Join(args[:len(words)], " ") == commands[i].name {
			return &commands[i], args[len(words):]
		}
	}
	return nil, nil
}

// subcommands are the words that follow group in the names of the commands,
// such as "generate" after "secret" or "policy" and "token" after "acl", or
// none if group is not the start of a longer name.
func subcommands(group []string) []string {
	var subs []string
	for _, c := range commands {
		words := strings.Fields(c.name)
		if len(words) > len(group) && slices.Equal(words[:len(group)], group) && !slices.Contains(subs, words[len(group)]) {
			subs = append(subs, words[len(group)])
		}
	}
	return subs
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage: nops <command> [flags] [argument]")
	fmt.Fprintln(w, "       nops serve [flags]")
	fmt.Fprintln(w, "       nops -version")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "serve runs the server. The other commands call its API, except the ones that")
	fmt.Fprintln(w, "say they run offline: set NOPS_ADDR and NOPS_TOKEN_FILE (or NOPS_TOKEN), or")
	fmt.Fprintln(w, "run \"nops login\".")
	fmt.Fprintln(w, "\"nops <command> -h\" lists their flags.")
	fmt.Fprintln(w)
	for _, c := range commands {
		fmt.Fprintf(w, "  %-34s %s\n", strings.TrimRight(c.name+" "+c.arg, " "), c.help)
	}
}

// writeJSON prints an answer of the API as it is, indented.
func writeJSON(w io.Writer, raw []byte) {
	var b bytes.Buffer
	if err := json.Indent(&b, raw, "", "  "); err != nil {
		b.Reset()
		b.Write(raw)
	}
	fmt.Fprintln(w, strings.TrimSpace(b.String()))
}

// confirm asks the question on stderr, unless -yes, and reads the answer from
// stdin. Anything but y or yes is a no, an empty stdin included.
func (k *call) confirm(question string) error {
	if k.yes {
		return nil
	}
	fmt.Fprintf(k.errOut, "%s [y/N] ", question)
	line, _ := k.in.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	if line == "" {
		fmt.Fprintln(k.errOut)
	}
	return errAborted
}
