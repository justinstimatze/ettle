package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/justinstimatze/ettle/internal/ettlemesh"
	"github.com/justinstimatze/ettle/internal/transport"
)

// The `ettle room` command collapses the leat-transport setup ceremony (create
// or clone a git repo, seed a HEAD, remember three env vars and an absolute
// path) into a one-time join, so day-to-day use is just `standup --room <name>`.
// A room is a private git repo used as a leat bus; the git URL is the invite.

// roomConfig is the saved per-room setup, written under the user config dir at
// <config>/ettle/rooms/<name>/config.json. Remote == "" means a local-only room.
type roomConfig struct {
	Name    string `json:"name"`
	RepoDir string `json:"repo_dir"`
	Remote  string `json:"remote"`
	Agent   string `json:"agent"`
}

func roomsBase() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("locate config dir: %w", err)
	}
	return filepath.Join(dir, "ettle", "rooms"), nil
}

func roomDir(name string) (string, error) {
	base, err := roomsBase()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, name), nil
}

func loadRoom(name string) (roomConfig, error) {
	dir, err := roomDir(name)
	if err != nil {
		return roomConfig{}, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return roomConfig{}, fmt.Errorf("room %q not found — run `ettle room join <git-url>` (or `ettle room list`): %w", name, err)
	}
	var rc roomConfig
	if err := json.Unmarshal(data, &rc); err != nil {
		return roomConfig{}, fmt.Errorf("room %q: corrupt config: %w", name, err)
	}
	return rc, nil
}

func saveRoom(rc roomConfig) error {
	dir, err := roomDir(rc.Name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rc, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "config.json"), data, 0o644)
}

// roomBus builds the leat transport for a configured room — what `--room <name>`
// resolves to, so standup needs no LEAT_* env vars or --transport string.
func roomBus(name string) (transport.Transport, error) {
	rc, err := loadRoom(name)
	if err != nil {
		return nil, err
	}
	return transport.NewLeatBus(rc.RepoDir, rc.Agent, rc.Remote, rc.Name)
}

// selectBus picks the transport for a standup run: a configured room (if --room
// is set) overrides the --transport string.
func selectBus(cfg runConfig) (transport.Transport, error) {
	if cfg.room != "" {
		return roomBus(cfg.room)
	}
	return busFor(cfg.transport, cfg.insecureLocal)
}

func runRoom(args []string) error {
	if len(args) == 0 {
		//lint:ignore ST1005 a usage message, printed as is
		return fmt.Errorf(`usage: ettle room <init|join|list|status>

  ettle room init <git-url>    start a room (creates + seeds it); the URL is the invite
  ettle room join <git-url>    join one on your machine        [--as <id>] [--name <room>]
  ettle room list              every room you are in — this project's, and any bus
  ettle room status [<room>]   who's here and what they're on (no key, no model call);
                               no argument = this project's room. --watch 30s to tail it.

This is the NO-PLATFORM bus: a private git repo, no server, for a team on neither
Linear nor GitHub. On either of those, "ettle init" is the path instead — a Linear
project or a private repo's Discussions carries the atoms, and there is no repo to
stand up. Day-to-day on any bus you run nothing: sessions publish themselves, and
the tangles involving you surface at the start of the next one.`)
	}
	switch args[0] {
	case "init":
		return roomInit(args[1:])
	case "join":
		return roomJoin(args[1:])
	case "list":
		return roomList()
	case "status", "who":
		return roomStatus(args[1:])
	default:
		return fmt.Errorf("unknown room subcommand %q (init | join | list | status)", args[0])
	}
}

// roomStatus is the presence view: who's in the room and what each is currently
// working on — read straight off the bus (the atoms standup already published),
// no tangle detection and no model call. This is the L0 co-presence layer: useful
// before any reconciliation, just "what is my crew's agents doing right now."
func roomStatus(args []string) error {
	fs := flag.NewFlagSet("room status", flag.ContinueOnError)
	watch := fs.Duration("watch", 0, "re-read every interval instead of printing once (e.g. --watch 30s) — the poor-man's tail; Ctrl-C to stop")
	name, rest := liftURL(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if name == "" {
		name = fs.Arg(0)
	}
	// Any transport, not just a leat room: with no argument this reads the project's
	// own recorded room, so `ettle room status` inside a checkout just works.
	room, transportName := splitRoomSpec(name)
	room, transportName = applyRoomFile(room, transportName)
	if room == "" && transportName == "" {
		return fmt.Errorf("no room: run `ettle init` in this project, or name one — `ettle room status <name|linear://room|github://owner/repo>`")
	}
	label := transportName
	if label == "" {
		label = room
	}

	if *watch <= 0 {
		return printRoomStatus(room, transportName, label)
	}
	for {
		if err := printRoomStatus(room, transportName, label); err != nil {
			// A transient read failure shouldn't end the tail — say so and keep going.
			fmt.Fprintln(os.Stderr, "ettle:", err)
		}
		time.Sleep(*watch)
	}
}

// printRoomStatus reads the bus once and renders the presence view. Opening and
// closing the bus per tick keeps --watch honest about the room's current state
// rather than reusing a connection that may have gone stale.
func printRoomStatus(room, transportName, label string) error {
	bus, err := selectBus(runConfig{room: room, transport: transportName})
	if err != nil {
		return err
	}
	defer bus.Close()

	envs, err := bus.Collect(context.Background())
	if err != nil {
		return err
	}
	var warnings []string
	if w, ok := bus.(interface{ Warnings() []string }); ok {
		warnings = w.Warnings()
	}
	// If the bus can turn ticket references in the atoms into links, do that — the
	// presence view is where someone asks "what is everyone on", and half the answer
	// is usually a ticket they'd otherwise go hunting for. Optional and non-fatal: only
	// Linear has issues, and a lookup failure must not cost the reader the whole view.
	var issues []transport.IssueRef
	if r, ok := bus.(interface {
		ResolveIssues(context.Context, []string) ([]transport.IssueRef, error)
	}); ok {
		if refs, err := r.ResolveIssues(context.Background(), issueIdents(envs)); err == nil {
			issues = refs
		} else {
			warnings = append(warnings, "issue links unavailable: "+err.Error())
		}
	}

	name := label
	// NOTE: the leat bus reads via Collect, which drops identity spoofs SILENTLY
	// (only Receive records warnings), so today this is effectively always empty —
	// the spoof is still dropped (security holds), just not surfaced here. The
	// rendering below is forward-compatible for when the transport reports them.
	fmt.Print(renderRoomStatus(name, envs, warnings, issues, time.Now()))
	return nil
}

// renderRoomStatus formats the presence view. Pure (now is injected) so it is
// testable without a clock or a bus.
func renderRoomStatus(name string, envs []transport.Envelope, warnings []string, issues []transport.IssueRef, now time.Time) string {
	sort.Slice(envs, func(i, j int) bool {
		return strings.ToLower(envs[i].Participant) < strings.ToLower(envs[j].Participant)
	})
	var b strings.Builder
	fmt.Fprintf(&b, "\n  room %q — %d present\n", name, len(envs))
	if len(envs) == 0 {
		// Transport-agnostic on purpose: this view now serves Linear and GitHub rooms
		// too, and it used to hand every one of them a leat-shaped command over a note
		// file that those users have no reason to have.
		b.WriteString("    nobody has published yet — a session publishes itself when it ends, once `ettle init` has wired the hooks\n")
	}
	// Stable type order, friendly framing — presence reads as "what are you doing".
	order := []ettlemesh.AtomType{ettlemesh.Intent, ettlemesh.Commitment, ettlemesh.Dependency, ettlemesh.Assumption}
	for _, e := range envs {
		who := e.Participant
		if e.Role != "" {
			who += " (" + e.Role + ")"
		}
		if fresh := freshnessLabel(e.EmittedAt, now); fresh != "" {
			who += " · " + fresh
		}
		fmt.Fprintf(&b, "\n    %s\n", who)
		if len(e.Atoms) == 0 {
			fmt.Fprintln(&b, "      (no atoms)")
			continue
		}
		for _, typ := range order {
			var items []ettlemesh.Atom
			for _, a := range e.Atoms {
				if a.Typ == typ {
					items = append(items, a)
				}
			}
			if len(items) == 0 {
				continue
			}
			fmt.Fprintf(&b, "      %s:\n", workLabel(typ))
			for _, a := range items {
				fmt.Fprintf(&b, "        • %s\n", roomAtomLine(a))
			}
		}
	}
	if len(warnings) > 0 {
		fmt.Fprintf(&b, "\n    ⚠ %d transport warning(s) (dropped identity spoofs / malformed lines):\n", len(warnings))
		for _, w := range warnings {
			fmt.Fprintf(&b, "      - %s\n", w)
		}
	}
	b.WriteString(renderIssueLinks(issues))
	return b.String()
}

// issueIdentRe matches a Linear-style ticket reference. Deliberately loose — it will
// match ISO-8601 and UTF-8 too — because the resolver drops anything the workspace
// doesn't own, and a false positive costs nothing while a missed ticket costs the
// reader a search.
var issueIdentRe = regexp.MustCompile(`\b[A-Z][A-Z0-9]{1,9}-[0-9]{1,6}\b`)

// issueIdents pulls the distinct ticket references out of a room's atoms, in the
// order they appear, capped so one noisy session can't turn the presence view into a
// link dump (or the filter into a 50-term query).
func issueIdents(envs []transport.Envelope) []string {
	const max = 20
	seen := map[string]bool{}
	var out []string
	for _, e := range envs {
		for _, a := range e.Atoms {
			for _, m := range issueIdentRe.FindAllString(a.Subject+" "+a.Content, -1) {
				if seen[m] {
					continue
				}
				seen[m] = true
				if out = append(out, m); len(out) == max {
					return out
				}
			}
		}
	}
	return out
}

// renderIssueLinks is the footer: the tickets this room's work actually refers to,
// resolved to real URLs. Sorted, because the order atoms happen to arrive in is not
// information.
func renderIssueLinks(issues []transport.IssueRef) string {
	if len(issues) == 0 {
		return ""
	}
	sorted := append([]transport.IssueRef(nil), issues...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Identifier < sorted[j].Identifier })
	var b strings.Builder
	b.WriteString("\n  issues this work refers to:\n")
	for _, r := range sorted {
		fmt.Fprintf(&b, "    %-10s %s\n", r.Identifier, r.Title)
		fmt.Fprintf(&b, "               %s\n", r.URL)
	}
	return b.String()
}

func workLabel(t ettlemesh.AtomType) string {
	switch t {
	case ettlemesh.Intent:
		return "working on"
	case ettlemesh.Commitment:
		// "committed to", not "committed" — in a tool whose atoms come out of coding
		// sessions, a bare "committed:" reads as git and the promise is lost.
		return "committed to"
	case ettlemesh.Dependency:
		return "depends on"
	case ettlemesh.Assumption:
		return "assuming"
	default:
		return string(t)
	}
}

func roomAtomLine(a ettlemesh.Atom) string {
	if strings.TrimSpace(a.Subject) != "" {
		return a.Subject + " — " + a.Content
	}
	return a.Content
}

// freshnessLabel turns an envelope's emit time into a coarse presence cue. Empty
// or unparseable yields "" (no cue) rather than a wrong one.
func freshnessLabel(emittedAt string, now time.Time) string {
	if emittedAt == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, emittedAt)
	if err != nil {
		return ""
	}
	// Two constraints pull against each other here, and the buckets are where they
	// settle.
	//
	// This must not claim presence. The bus is written by session-end hooks, so a
	// fresh envelope means a session ENDED recently; it is no evidence anyone is at
	// the keyboard. The old label for this bucket was "active", which read as exactly
	// that, and two people showed as active while neither was running anything.
	//
	// It must also stay coarse. A per-minute age across a team is a working-patterns
	// feed — who starts at six, who stopped at two, who was up at three — which is the
	// surveillance property the design refuses (docs/ADOPTION.md). Resolution here is
	// a privacy setting, so the buckets stay wide and the wording carries the fix.
	switch d := now.Sub(t); {
	case d < 0: // clock skew between machines; never render a negative age
		return "recently"
	case d < 2*time.Hour:
		return "recently"
	case d < 24*time.Hour:
		return "today"
	case d < 48*time.Hour:
		return "yesterday"
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours())/24)
	}
}

// roomInit starts a room: clone <git-url> (or create a local-only repo with no
// URL), ensure a born HEAD, and save the config. The first person runs this.
func roomInit(args []string) error {
	fs := flag.NewFlagSet("room init", flag.ContinueOnError)
	as := fs.String("as", defaultAgent(), "your agent id in this room (becomes your lane filename)")
	name := fs.String("name", "", "room name (default: derived from the git URL, or \"local\")")
	url, rest := liftURL(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if url == "" {
		url = fs.Arg(0)
	}
	agent := transport.SanitizeID(*as)

	rname := transport.SanitizeID(*name)
	if *name == "" {
		if url != "" {
			rname = roomNameFromURL(url)
		} else {
			rname = "local"
		}
	}

	dir, err := roomDir(rname)
	if err != nil {
		return err
	}
	repoDir := filepath.Join(dir, "repo")
	remote := ""
	if url != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if _, err := git("", "clone", url, repoDir); err != nil {
			return err
		}
		remote = "origin"
	} else {
		if err := os.MkdirAll(repoDir, 0o755); err != nil {
			return err
		}
		if _, err := git(repoDir, "init", "-b", "main"); err != nil {
			return err
		}
	}
	if err := ensureSeed(repoDir, remote); err != nil {
		return err
	}
	if err := saveRoom(roomConfig{Name: rname, RepoDir: repoDir, Remote: remote, Agent: agent}); err != nil {
		return err
	}

	fmt.Printf("room %q ready (you are %q)\n", rname, agent)
	if url != "" {
		fmt.Printf("  invite your crew:  ettle room join %s\n", url)
	} else {
		fmt.Printf("  local-only (no remote yet) — add one with:  git -C %s remote add origin <url>\n", repoDir)
	}
	printRoomNextSteps(rname, agent)
	return nil
}

// printRoomNextSteps tells a fresh member what to run NEXT — branching on whether
// they have an API key, because the two paths are genuinely different and the
// wrong one is a dead end. Printing the CLI form unconditionally used to hand a
// keyless joiner the single command guaranteed to fail for them, two steps into
// their first minute with the tool.
func printRoomNextSteps(rname, agent string) {
	if apiKey() != "" {
		fmt.Println("  use it:")
		fmt.Printf("    ettle standup --room %s --me %s notes.md   # reconcile the room (uses your key)\n", rname, agent)
		fmt.Printf("    ettle room status %s                      # or just see who's here (no model call)\n", rname)
		return
	}
	// No key. Say so before the commands, so the ordering reads as deliberate.
	fmt.Println("  no ANTHROPIC_API_KEY here — you don't need one to take part:")
	fmt.Printf("    ettle room status %s                       # who's in the room, what they're on\n", rname)
	fmt.Printf("    claude mcp add ettle -- ettle mcp --room %s  # your agent distills locally and emits\n", rname)
	fmt.Println("      (then ask your agent for the `ettle_distill` prompt; your raw notes never leave this machine)")
	fmt.Println("  reconciling the room (ettle standup / ettle_horizon) does need a key — one per room, not one per person.")
}

// roomJoin joins an existing room by cloning its git URL and saving the config.
func roomJoin(args []string) error {
	fs := flag.NewFlagSet("room join", flag.ContinueOnError)
	as := fs.String("as", defaultAgent(), "your agent id in this room (becomes your lane filename)")
	name := fs.String("name", "", "room name (default: derived from the git URL)")
	url, rest := liftURL(args)
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if url == "" {
		url = fs.Arg(0)
	}
	if url == "" {
		return fmt.Errorf("usage: ettle room join <git-url> [--as <id>] [--name <room>]")
	}
	agent := transport.SanitizeID(*as)
	rname := transport.SanitizeID(*name)
	if *name == "" {
		rname = roomNameFromURL(url)
	}

	dir, err := roomDir(rname)
	if err != nil {
		return err
	}
	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if _, err := git("", "clone", url, repoDir); err != nil {
		return err
	}
	if err := ensureSeed(repoDir, "origin"); err != nil {
		return err
	}
	if err := saveRoom(roomConfig{Name: rname, RepoDir: repoDir, Remote: "origin", Agent: agent}); err != nil {
		return err
	}

	fmt.Printf("joined room %q (you are %q)\n", rname, agent)
	printRoomNextSteps(rname, agent)
	return nil
}

// roomList answers "which rooms am I in" for EVERY bus, not only the git-repo one.
// Listing just the leat rooms is how someone standing inside a working Linear room
// gets told they have none: the room is in the directory map and the identity registry,
// not in the rooms directory, which only the no-platform bus ever writes to.
func roomList() error {
	var b strings.Builder
	n := 0

	here := ""
	if rf, ok := currentRoomFile(); ok {
		n++
		here = rf.Spec
		me := loadIdentity(rf.Spec)
		if me == "" {
			me = "(not set — pass --me once)"
		}
		fmt.Fprintf(&b, "  this project\n    %-24s  you=%s\n      %s\n", rf.Spec, me, rf.Path)
	}

	// The project's own room is already above; repeating it under "elsewhere" would
	// read as two rooms.
	var elsewhere []knownRoom
	for _, r := range knownRooms() {
		if r.Spec != here {
			elsewhere = append(elsewhere, r)
		}
	}
	if len(elsewhere) > 0 {
		fmt.Fprint(&b, gap(b.Len()), "  rooms on this machine\n")
		for _, r := range elsewhere {
			n++
			fmt.Fprintf(&b, "    %-24s  you=%s\n", r.Spec, r.Me)
		}
	}

	leat, err := leatRooms()
	if err != nil {
		return err
	}
	if len(leat) > 0 {
		fmt.Fprint(&b, gap(b.Len()), "  git-repo rooms\n")
		for _, rc := range leat {
			n++
			remote := rc.Remote
			if remote == "" {
				remote = "(local-only)"
			}
			fmt.Fprintf(&b, "    %-18s  you=%-12s  remote=%s\n      %s\n", rc.Name, rc.Agent, remote, rc.RepoDir)
		}
	}

	if n == 0 {
		fmt.Println("no rooms yet — `ettle init` sets one up on Linear or GitHub for the project\n" +
			"you are standing in; `ettle room init <git-url>` starts the no-platform one.")
		return nil
	}
	fmt.Print(b.String())
	return nil
}

// gap separates a heading from what came before it, and prints nothing when it
// is the first thing on the page.
func gap(written int) string {
	if written == 0 {
		return ""
	}
	return "\n"
}

// leatRooms reads the git-repo bus registry — the only rooms that live in a directory,
// because they are the only ones ettle has to clone.
func leatRooms() ([]roomConfig, error) {
	base, err := roomsBase()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []roomConfig
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		rc, err := loadRoom(e.Name())
		if err != nil {
			continue
		}
		out = append(out, rc)
	}
	return out, nil
}

// --- helpers ---------------------------------------------------------------

// liftURL pulls a leading positional URL out of args before flag parsing,
// because Go's flag package stops at the first non-flag token — so without this
// `room init <url> --as alice` would silently ignore --as. Returns the URL (""
// if the first arg is a flag) and the remaining args to hand to fs.Parse. The
// caller still falls back to fs.Arg(0) for the flags-first form
// (`room init --as alice <url>`).
func liftURL(args []string) (url string, rest []string) {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return args[0], args[1:]
	}
	return "", args
}

func defaultAgent() string {
	for _, k := range []string{"USER", "USERNAME", "LOGNAME"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return "me"
}

// roomNameFromURL derives a room name from a git URL's last path segment, e.g.
// git@github.com:crew/standup-room.git -> standup-room.
func roomNameFromURL(url string) string {
	u := strings.TrimRight(strings.TrimSuffix(strings.TrimSpace(url), ".git"), "/")
	if i := strings.LastIndexAny(u, "/:"); i >= 0 {
		u = u[i+1:]
	}
	return transport.SanitizeID(u)
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %v\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

// ensureSeed guarantees repoDir has a born HEAD (leat.New requires one). If the
// repo has no commits, it writes a seed commit; if a remote is set, it pushes so
// the room is initialized for everyone who joins.
func ensureSeed(repoDir, remote string) error {
	if _, err := git(repoDir, "rev-parse", "HEAD"); err == nil {
		return nil // already has history
	}
	readme := filepath.Join(repoDir, "README.md")
	if err := os.WriteFile(readme, []byte("# ettle room\n\nA leat message bus (per-author lanes under channels/). Managed by `ettle room`.\n"), 0o644); err != nil {
		return err
	}
	if _, err := git(repoDir, "add", "README.md"); err != nil {
		return err
	}
	if _, err := git(repoDir, "-c", "user.name=ettle", "-c", "user.email=ettle@local", "commit", "-m", "ettle: seed room"); err != nil {
		return err
	}
	if remote != "" {
		if _, err := git(repoDir, "push", "-u", remote, "HEAD"); err != nil {
			return err
		}
	}
	return nil
}
