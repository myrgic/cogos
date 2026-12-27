// cli_maintenance.go — `cogos maintenance` subcommand: declare, list and clear
// org or constellation maintenance windows (internal/maintenance).
package engine

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/myrgic/cogos/internal/maintenance"
)

// maintenanceLedgerSession is the ledger bucket declarations and cleanups are
// recorded in.
const maintenanceLedgerSession = "maintenance"

const maintenanceUsage = `Usage:
  cogos maintenance declare NAME --scope org:NAME|constellation:NAME
        (--for 4h | --until 2026-01-02T00:00:00-05:00) --allow TEXT [--allow TEXT ...]
        [--ask TEXT ...] [--member NAME ...] [--starts TIME] [--conduct TEXT] [--reason TEXT] [--by WHO]
  cogos maintenance list [--json]
  cogos maintenance clear NAME

Each command takes --workspace PATH after its name.
`

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, "; ") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

func runMaintenanceCmd(args []string, defaultWorkspace string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, maintenanceUsage)
		return 1
	}
	var err error
	switch args[0] {
	case "declare":
		err = maintenanceDeclare(args[1:], defaultWorkspace, time.Now(), stdout, stderr)
	case "list":
		err = maintenanceList(args[1:], defaultWorkspace, time.Now(), stdout, stderr)
	case "clear":
		err = maintenanceClear(args[1:], defaultWorkspace, stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, maintenanceUsage)
		return 0
	default:
		fmt.Fprint(stderr, maintenanceUsage)
		return 1
	}
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func maintenanceFlags(verb, defaultWorkspace string, stderr io.Writer) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("maintenance "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs, fs.String("workspace", defaultWorkspace, "Workspace root path (auto-detected from cwd if empty)")
}

// maintenanceName takes the leading NAME, which the flag package would
// otherwise stop at.
func maintenanceName(args []string) (string, []string, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", nil, errors.New("the window's NAME comes first")
	}
	return args[0], args[1:], nil
}

func maintenanceWorkspace(root string) (string, error) {
	if root != "" {
		return root, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	return findWorkspaceRoot(wd)
}

func maintenanceDeclare(args []string, defaultWorkspace string, now time.Time, stdout, stderr io.Writer) error {
	name, args, err := maintenanceName(args)
	if err != nil {
		return err
	}
	fs, workspace := maintenanceFlags("declare", defaultWorkspace, stderr)
	scope := fs.String("scope", "", "org:<name> or constellation:<name> (required)")
	length := fs.Duration("for", 0, "How long the window lasts, e.g. 4h")
	until := fs.String("until", "", "When it ends, RFC 3339 with an offset")
	starts := fs.String("starts", "", "When it starts, RFC 3339 with an offset (default now)")
	conduct := fs.String("conduct", "Announce each action before you take it, and say when it is done.", "How agents should act during the window")
	reason := fs.String("reason", "", "Why the window is open")
	by := fs.String("by", os.Getenv("USER"), "Who is declaring it")
	var allow, ask, members stringList
	fs.Var(&allow, "allow", "Something agents may do without asking (repeatable, required)")
	fs.Var(&ask, "ask", "Something that still needs a go-ahead (repeatable)")
	fs.Var(&members, "member", "A node or resource covered; omit to cover all of the scope (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}

	w := maintenance.Window{
		Name: name, Members: members, Starts: now.Truncate(time.Second),
		Allows: allow, StillAsk: ask, Conduct: *conduct, Reason: *reason, DeclaredBy: *by,
	}
	if w.Scope, err = maintenance.ParseScope(*scope); err != nil {
		return err
	}
	if *starts != "" {
		if w.Starts, err = time.Parse(time.RFC3339, *starts); err != nil {
			return fmt.Errorf("--starts: %w", err)
		}
	}
	switch {
	case (*length != 0) == (*until != ""):
		return errors.New("give exactly one of --for and --until")
	case *until != "":
		if w.Ends, err = time.Parse(time.RFC3339, *until); err != nil {
			return fmt.Errorf("--until: %w", err)
		}
	default:
		w.Ends = w.Starts.Add(*length)
	}
	if !w.Ends.After(now) {
		return errors.New("the window would already be over")
	}

	root, err := maintenanceWorkspace(*workspace)
	if err != nil {
		return err
	}
	if err := maintenance.Declare(root, w); err != nil {
		return err
	}
	recordMaintenance(root, "maintenance.declared", map[string]any{
		"name": w.Name, "scope": w.Scope.String(), "declared_by": w.DeclaredBy,
		"starts": w.Starts.Format(time.RFC3339), "ends": w.Ends.Format(time.RFC3339),
	}, stderr)
	fmt.Fprint(stdout, maintenance.Render(maintenance.Set{Windows: []maintenance.Window{w}}, now))
	return nil
}

func maintenanceList(args []string, defaultWorkspace string, now time.Time, stdout, stderr io.Writer) error {
	fs, workspace := maintenanceFlags("list", defaultWorkspace, stderr)
	jsonOut := fs.Bool("json", false, "Output as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := maintenanceWorkspace(*workspace)
	if err != nil {
		return err
	}
	set, err := maintenance.Load(root)
	if err != nil {
		return err
	}
	if *jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(maintenanceReport(set, now))
	}
	text := maintenance.Render(set, now)
	if text == "" {
		text = "No maintenance windows declared.\n"
	}
	fmt.Fprint(stdout, text)
	return nil
}

func maintenanceClear(args []string, defaultWorkspace string, stdout, stderr io.Writer) error {
	name, args, err := maintenanceName(args)
	if err != nil {
		return err
	}
	fs, workspace := maintenanceFlags("clear", defaultWorkspace, stderr)
	if err := fs.Parse(args); err != nil {
		return err
	}
	root, err := maintenanceWorkspace(*workspace)
	if err != nil {
		return err
	}
	if err := maintenance.Clear(root, name); err != nil {
		return err
	}
	recordMaintenance(root, "maintenance.cleared", map[string]any{"name": name}, stderr)
	fmt.Fprintf(stdout, "Cleared %s.\n", name)
	return nil
}

// recordMaintenance puts the change in the ledger. The file is already
// written or removed, so a ledger failure is reported and does not undo it.
func recordMaintenance(root, eventType string, data map[string]any, stderr io.Writer) {
	err := AppendEvent(root, maintenanceLedgerSession, &EventEnvelope{
		HashedPayload: EventPayload{
			Type: eventType, Timestamp: nowISO(), SessionID: maintenanceLedgerSession, Data: data,
		},
		Metadata: EventMetadata{Source: "maintenance-cli"},
	})
	if err != nil {
		fmt.Fprintf(stderr, "warning: the change is made but not in the ledger: %v\n", err)
	}
}

type maintenanceWindowReport struct {
	maintenance.Window
	State maintenance.State `json:"state"`
}

type maintenanceSetReport struct {
	AsOf     time.Time                 `json:"as_of"`
	Windows  []maintenanceWindowReport `json:"windows"`
	Problems []maintenance.Problem     `json:"problems,omitempty"`
	Guidance string                    `json:"guidance,omitempty"`
}

func maintenanceReport(set maintenance.Set, now time.Time) maintenanceSetReport {
	r := maintenanceSetReport{
		AsOf: now.UTC(), Windows: []maintenanceWindowReport{}, Problems: set.Problems,
		Guidance: maintenance.Render(set, now),
	}
	for _, w := range set.Windows {
		r.Windows = append(r.Windows, maintenanceWindowReport{Window: w, State: w.StateAt(now)})
	}
	return r
}
