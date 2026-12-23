// Command gc-database plans and provisions isolated project databases on one
// operator-owned development engine.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/GoreeCloud/database/internal/admin"
	"github.com/GoreeCloud/database/internal/api"
	"github.com/GoreeCloud/database/internal/control"
	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/database/internal/provision"
	"github.com/GoreeCloud/database/internal/serve"
)

const (
	exitOK = iota
	exitFailure
	exitUsage
	exitRefused
	exitDrift
)

const usage = `usage: gc-database COMMAND [OPTIONS] [PROJECT]

Offline:
  plan PROJECT                                   show planned names; no connection

Synthetic development engine only (all need --engine FILE):
  preflight                                      check the engine; changes nothing
  init                                           create or upgrade the control catalog
  provision --operation UUID PROJECT             create an isolated database; repeatable
  verify PROJECT                                 compare the engine with the plan
  migrate --operation UUID --dir DIR PROJECT     apply pending migrations; repeatable
  history PROJECT                                list applied migrations
  status --operation UUID                        show one operation
  issue --role ROLE --output FILE [--ttl 24h] PROJECT
                                                 write a new password to a private file
  renew --role ROLE --output FILE [--ttl 24h] PROJECT
                                                 replace the password in that file; refused
                                                 for a login that is turned off
  revoke --role ROLE PROJECT                     disable a login and end its sessions
  rollback --operation UUID --confirm PROJECT PROJECT
                                                 remove a project that holds no objects
  prune [--keep-days 365]                        remove old entries from every project's
                                                 record of changes

Data API, on a private Unix socket:
  serve --config FILE                            answer row requests; see docs/DATA-API.md

  probe --socket PATH                            report whether an API answers there

Administration API, off unless its file turns it on:
  serve-admin --config FILE                      let named people manage projects by
                                                 signing in; see docs/ADMIN-API.md

ROLE is app, reader, migrate or api. Exit codes: 0 done, 1 failed, 2 usage,
3 refused without change, 4 differences found.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

type options struct {
	engine, operation, confirm, role, output, dir string
	ttl                                           time.Duration
	keepDays                                      int
}

// command lists the options a command requires and whether it takes a project.
type command struct {
	flags   []string
	project bool
	run     func(context.Context, *control.Manager, options, string) (any, error)
}

var errDrift = errors.New("the engine differs from the plan")

var commands = map[string]command{
	"preflight": {nil, false, func(ctx context.Context, m *control.Manager, _ options, _ string) (any, error) {
		report, err := m.Preflight(ctx)
		if err == nil && len(report.Problems) > 0 {
			err = control.ErrEngineRefused
		}
		return report, err
	}},
	"init": {nil, false, func(ctx context.Context, m *control.Manager, _ options, _ string) (any, error) {
		return map[string]string{"catalog": "ready"}, m.Init(ctx)
	}},
	"provision": {[]string{"operation"}, true, func(ctx context.Context, m *control.Manager, o options, project string) (any, error) {
		return m.Provision(ctx, o.operation, project)
	}},
	"verify": {nil, true, func(ctx context.Context, m *control.Manager, _ options, project string) (any, error) {
		drift, err := m.Verify(ctx, project)
		if err == nil && len(drift) > 0 {
			err = errDrift
		}
		return map[string]any{"project": project, "differences": drift}, err
	}},
	"migrate": {[]string{"operation", "dir"}, true, func(ctx context.Context, m *control.Manager, o options, project string) (any, error) {
		set, err := control.LoadMigrations(o.dir)
		if err != nil {
			return nil, err
		}
		return m.Migrate(ctx, o.operation, project, set)
	}},
	"history": {nil, true, func(ctx context.Context, m *control.Manager, _ options, project string) (any, error) {
		return m.History(ctx, project)
	}},
	"status": {[]string{"operation"}, false, func(ctx context.Context, m *control.Manager, o options, _ string) (any, error) {
		return m.Status(ctx, o.operation)
	}},
	"issue": {[]string{"role", "output"}, true, func(ctx context.Context, m *control.Manager, o options, project string) (any, error) {
		expires, err := m.IssueCredential(ctx, project, o.role, o.ttl, o.output)
		return map[string]any{"project": project, "role": o.role, "file": o.output, "expires_at": expires}, err
	}},
	"renew": {[]string{"role", "output"}, true, func(ctx context.Context, m *control.Manager, o options, project string) (any, error) {
		expires, err := m.RenewCredential(ctx, project, o.role, o.ttl, o.output)
		return map[string]any{"project": project, "role": o.role, "file": o.output, "expires_at": expires}, err
	}},
	"revoke": {[]string{"role"}, true, func(ctx context.Context, m *control.Manager, o options, project string) (any, error) {
		return map[string]string{"project": project, "role": o.role, "login": "revoked"}, m.RevokeCredential(ctx, project, o.role)
	}},
	"prune": {nil, false, func(ctx context.Context, m *control.Manager, o options, _ string) (any, error) {
		results, err := m.Prune(ctx, o.keepDays)
		return map[string]any{"kept_days": o.keepDays, "projects": results}, err
	}},
	"rollback": {[]string{"operation", "confirm"}, true, func(ctx context.Context, m *control.Manager, o options, project string) (any, error) {
		return m.Rollback(ctx, o.operation, project)
	}},
}

func run(ctx context.Context, args []string, out, stderr io.Writer) int {
	bad := func(message string) int {
		fmt.Fprintf(stderr, "%s\n\n%s", message, usage)
		return exitUsage
	}
	if len(args) == 0 {
		return bad("a command is required")
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprint(out, usage)
		return exitOK
	}
	if args[0] == "plan" {
		if len(args) != 2 {
			return bad("plan needs exactly one project")
		}
		plan, err := provision.Preview(args[1])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return exitUsage
		}
		return emit(out, stderr, plan)
	}
	if run := map[string]func(context.Context, string, io.Writer) error{"serve": api.Serve, "serve-admin": admin.Serve}[args[0]]; run != nil {
		if len(args) != 3 || args[1] != "--config" {
			return bad(args[0] + " needs --config FILE")
		}
		if err := run(ctx, args[2], stderr); err != nil {
			fmt.Fprintln(stderr, err)
			return exitRefused
		}
		return exitOK
	}
	if args[0] == "probe" {
		if len(args) != 3 || args[1] != "--socket" {
			return bad("probe needs --socket PATH")
		}
		if err := serve.Probe(ctx, args[2]); err != nil {
			fmt.Fprintln(stderr, err)
			return exitFailure
		}
		return exitOK
	}
	c, ok := commands[args[0]]
	if !ok {
		return bad("unknown command")
	}

	var o options
	set := flag.NewFlagSet(args[0], flag.ContinueOnError)
	set.SetOutput(io.Discard)
	set.StringVar(&o.engine, "engine", "", "")
	needs := append([]string{"engine"}, c.flags...)
	for _, name := range c.flags {
		set.StringVar(map[string]*string{
			"operation": &o.operation, "confirm": &o.confirm, "role": &o.role, "output": &o.output, "dir": &o.dir,
		}[name], name, "", "")
	}
	if args[0] == "issue" || args[0] == "renew" {
		set.DurationVar(&o.ttl, "ttl", 24*time.Hour, "")
	}
	if args[0] == "prune" {
		set.IntVar(&o.keepDays, "keep-days", control.KeepDaysDefault, "")
	}
	if err := set.Parse(args[1:]); err != nil {
		return bad(err.Error())
	}
	for _, name := range needs {
		if set.Lookup(name).Value.String() == "" {
			return bad("--" + name + " is required")
		}
	}
	project := ""
	if c.project {
		if set.NArg() != 1 {
			return bad("exactly one project is required, after the options")
		}
		project = set.Arg(0)
		if _, err := provision.Preview(project); err != nil {
			fmt.Fprintln(stderr, err)
			return exitUsage
		}
	} else if set.NArg() != 0 {
		return bad("unexpected argument")
	}
	if args[0] == "rollback" && o.confirm != project {
		return bad("--confirm must repeat the project name")
	}

	config, err := engine.LoadConfig(o.engine)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitRefused
	}
	limit := 2 * time.Minute
	if args[0] == "migrate" || args[0] == "prune" {
		limit = time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	result, err := c.run(ctx, control.New(config), o, project)
	if err == nil {
		return emit(out, stderr, result)
	}
	fmt.Fprintln(stderr, err)
	switch {
	case errors.Is(err, errDrift):
		if code := emit(out, stderr, result); code != exitOK {
			return code
		}
		return exitDrift
	case args[0] == "prune" && !control.Refused(err):
		emit(out, stderr, result) // Name the projects that failed.
		return exitFailure
	case errors.Is(err, control.ErrEngineRefused):
		if args[0] == "preflight" {
			emit(out, stderr, result)
		}
		return exitRefused
	case control.Refused(err):
		return exitRefused
	}
	return exitFailure
}

func emit(out, stderr io.Writer, value any) int {
	encoder := json.NewEncoder(out)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		fmt.Fprintln(stderr, "unable to write result")
		return exitFailure
	}
	return exitOK
}
