// Command tcloud is the control plane, the proxy, the node agent and the CLI.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/Diptyajeet/tiny-cloud/internal/api"
)

// version is set when a release is built.
var version = "dev"

type command struct {
	name, args, help string
	run              func(args []string) error
}

var commands []command

func init() {
	commands = []command{
		{"init", "", "write a tcloud.yaml if there is none, and add the git remote", cmdInit},
		{"login", "<url>", "remember the address and token of a control plane", cmdLogin},
		{"deploy", "", "push the current commit and follow its deploy", cmdDeploy},
		{"apps", "[rm <app>]", "list apps, or delete one", cmdApps},
		{"status", "[app]", "show replicas and the last deploy", cmdStatus},
		{"logs", "[app]", "show output of all replicas (--follow, --tail N)", cmdLogs},
		{"releases", "[app]", "show the release history", cmdReleases},
		{"scale", "[app] <n>", "set the number of replicas", cmdScale},
		{"rollback", "[app] [release]", "return to an earlier release", cmdRollback},
		{"secrets", "[list|set|unset] ...", "manage secret environment variables", cmdSecrets},
		{"nodes", "[token|rm <node>]", "list machines, or let one join", cmdNodes},
		{"backup", "<file>", "save apps, releases and encrypted secrets", cmdBackup},
		{"doctor", "", "check whether this machine can run the platform", cmdDoctor},
		{"server", "", "run the control plane", cmdServer},
		{"proxy", "", "run the reverse proxy", cmdProxy},
		{"agent", "[cleanup]", "run containers on this machine", cmdAgent},
		{"restore", "<file>", "create a data directory from a backup", cmdRestore},
		{"version", "", "print the version", func([]string) error { fmt.Println("tcloud", version); return nil }},
	}
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "tcloud: a small self-hosted cloud. A learning project, not safe for untrusted code.\n\nUsage: tcloud <command> [arguments]")
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for i, c := range commands {
		if i == 0 {
			fmt.Fprintln(t, "\nApps:")
		}
		if c.name == "nodes" {
			fmt.Fprintln(t, "\nOperations:")
		}
		fmt.Fprintf(t, "  %s %s\t%s\n", c.name, c.args, c.help)
	}
	t.Flush()
	fmt.Fprintln(w, "\nMost commands accept --json. Without [app], the name comes from ./tcloud.yaml.")
}

// errSilent ends the program with code 1 after the reason has been printed.
var errSilent = errors.New("")

func main() {
	if len(os.Args) < 2 {
		usage(os.Stderr)
		os.Exit(2)
	}
	name, args := os.Args[1], os.Args[2:]
	if code, ok := hiddenCommand(name, args); ok {
		os.Exit(code)
	}
	switch name {
	case api.HookCommand:
		os.Exit(api.HookMain())
	case "git-credential":
		os.Exit(gitCredential(args))
	case "help", "-h", "--help":
		usage(os.Stdout)
		return
	}
	i := slices.IndexFunc(commands, func(c command) bool { return c.name == name })
	if i < 0 {
		fmt.Fprintf(os.Stderr, "tcloud: unknown command %q; run \"tcloud help\"\n", name)
		os.Exit(2)
	}
	err := commands[i].run(args)
	switch {
	case err == nil:
	case errors.Is(err, flag.ErrHelp):
	case errors.Is(err, errSilent):
		os.Exit(1)
	default:
		fmt.Fprintln(os.Stderr, "tcloud "+name+":", err)
		os.Exit(1)
	}
}

// parse accepts flags before and after positional arguments.
func parse(f *flag.FlagSet, args []string) (rest []string, err error) {
	for {
		if err := f.Parse(args); err != nil {
			return nil, err
		}
		if f.NArg() == 0 {
			return rest, nil
		}
		if n := len(args) - f.NArg(); n > 0 && args[n-1] == "--" {
			return append(rest, f.Args()...), nil
		}
		rest, args = append(rest, f.Arg(0)), f.Args()[1:]
	}
}

func flags(name string) *flag.FlagSet { return flag.NewFlagSet("tcloud "+name, flag.ContinueOnError) }

func plural(n int, s string) string {
	if n == 1 {
		return "1 " + s
	}
	return fmt.Sprintf("%d %ss", n, s)
}

func table(rows [][]string) {
	t := tabwriter.NewWriter(os.Stdout, 0, 0, 3, ' ', 0)
	for _, r := range rows {
		fmt.Fprintln(t, strings.Join(r, "\t"))
	}
	t.Flush()
}
