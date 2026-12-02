package repo

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Ervisio/ErvisioRepoCLI/internal/api"
	"github.com/Ervisio/ErvisioRepoCLI/internal/cmdutil"
	"github.com/Ervisio/ErvisioRepoCLI/internal/ghrepo"
)

// The import endpoints live in the native API (/api/v1): the GitHub-shaped
// import of /api/v3 cannot carry modes, links, credentials or kinds.
const (
	importsEndpoint = "POST /api/v1/imports"
	importUnsupport = "Importing a repository from a Git URL"
)

// pollInterval is the time between two reads of a running import.
var pollInterval = 2 * time.Second

var (
	uuidRE      = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	importKinds = []string{"labels", "milestones", "pulls", "issues", "releases", "actions"}
)

// importState is the Import object of the native API.
type importState struct {
	ID           string   `json:"id"`
	RepoID       string   `json:"repoId"`
	RepoFullName string   `json:"repoFullName"`
	URL          string   `json:"url"`
	Provider     string   `json:"provider"`
	CredentialID string   `json:"credentialId"`
	Mode         string   `json:"mode"`
	ParentRepoID string   `json:"parentRepoId"`
	Link         string   `json:"link"`
	Include      []string `json:"include"`
	LFS          bool     `json:"lfs"`
	Source       string   `json:"source"`
	Status       string   `json:"status"`
	Step         string   `json:"step"`
	LastError    string   `json:"lastError"`
	Notes        []string `json:"notes"`
	CreatedAt    string   `json:"createdAt"`
	StartedAt    string   `json:"startedAt"`
	FinishedAt   string   `json:"finishedAt"`
}

func (i *importState) finished() bool {
	return i.Status == "done" || i.Status == "error" || i.Status == "cancelled"
}

// importJSONFields are the --json fields of the import commands; they are
// the names of the API.
var importJSONFields = []string{
	"id", "repoId", "repoFullName", "url", "provider", "credentialId", "mode", "parentRepoId", "link",
	"include", "lfs", "source", "status", "step", "lastError", "notes", "createdAt", "startedAt", "finishedAt",
}

func (i *importState) exportFields() map[string]any {
	include, notes := i.Include, i.Notes
	if include == nil {
		include = []string{}
	}
	if notes == nil {
		notes = []string{}
	}
	return map[string]any{
		"id": i.ID, "repoId": i.RepoID, "repoFullName": i.RepoFullName, "url": i.URL, "provider": i.Provider,
		"credentialId": i.CredentialID, "mode": i.Mode, "parentRepoId": i.ParentRepoID, "link": i.Link,
		"include": include, "lfs": i.LFS, "source": i.Source, "status": i.Status, "step": i.Step,
		"lastError": i.LastError, "notes": notes, "createdAt": i.CreatedAt, "startedAt": i.StartedAt,
		"finishedAt": i.FinishedAt,
	}
}

// importPreview is the ImportPreview object of the native API.
type importPreview struct {
	URL             string `json:"url"`
	Provider        string `json:"provider"`
	NeedsCredential bool   `json:"needsCredential"`
	Fork            bool   `json:"fork"`
	ParentURL       string `json:"parentUrl"`
	ForkOf          []struct {
		FullName string `json:"fullName"`
		Via      string `json:"via"`
	} `json:"forkOf"`
}

type importOptions struct {
	owner, name, description     string
	visibility                   string
	public, private, internal    bool
	forkOf                       string
	upstream                     bool
	link, include, credential    string
	lfs, noWait                  bool
	exporter                     cmdutil.Exporter
	targetOwner, targetName, url string
}

func newImport(f *cmdutil.Factory) *cmdutil.Command {
	o := &importOptions{}
	c := &cmdutil.Command{
		Use:   "import <url> [<owner/name>]",
		Short: "Import a repository from any Git URL",
		Long: `Import a repository from any Git remote (https or ssh) into a new ErvisioRepo
repository. Every branch and tag is copied by the server in the background; the
command waits for it to finish and prints progress lines on stderr. With
--no-wait it prints the import id and exits.

The new repository is named after the URL and owned by you. Give the owner and
name as a second argument (<owner/name> or just <name>) or with --owner and
--name. The visibility is the server default (private) unless --visibility,
--public, --private or --internal is given.

Modes:
  default        an independent repository
  --fork-of      a fork of a local repository the remote shares history with
  --upstream     keep following the remote as its upstream ("fork of <url>")

When the remote is a fork of a repository that is already on this server (and
you gave neither --fork-of nor --upstream), eg asks whether to create the
import as a fork of it; non-interactively it prints a hint instead.

--link leaves a link to the remote after the import: mirror (pull), backup
(push) or sync (both); backup and sync need --credential. --include selects the
non-git data to import (the provider must have an importer; all it supports by
default, "none" for git data only). --credential is the id or the name of a
credential saved on the server for the remote.

Manage a running import with eg repo import status and eg repo import cancel.`,
		Example: `# import a public repository
$ eg repo import https://github.com/cli/cli

# import it into an organization with another name, as a mirror
$ eg repo import https://gitlab.com/group/project my-org/project --link mirror

# import a private repository with a saved credential, git data only
$ eg repo import git@example.org:team/app.git --credential my-token --include none --private

# import as a fork of a repository on this server
$ eg repo import https://github.com/cli/cli --fork-of my-org/cli

# start the import and do not wait
$ eg repo import https://github.com/cli/cli --no-wait`,
		GroupID: "general",
		Flags:   cmdutil.NewFlagSet("import"),
		Args:    cmdutil.RangeArgs(1, 2, "a remote URL is required"),
	}
	fl := c.Flags
	fl.StringVarP(&o.owner, "owner", "", "", "Owner (user or organization) of the new repository")
	fl.StringVarP(&o.name, "name", "", "", "Name of the new repository")
	fl.StringVarP(&o.description, "description", "d", "", "Description of the new repository")
	fl.EnumVarP(&o.visibility, "visibility", "", "", []string{"public", "private", "internal"}, "Visibility of the new repository")
	fl.BoolVarP(&o.public, "public", "", false, "Make the new repository public")
	fl.BoolVarP(&o.private, "private", "", false, "Make the new repository private")
	fl.BoolVarP(&o.internal, "internal", "", false, "Make the new repository internal")
	fl.StringVarP(&o.forkOf, "fork-of", "", "", "Create the import as a fork of the local `repository` (owner/name)")
	fl.BoolVarP(&o.upstream, "upstream", "", false, "Keep following the remote as the upstream of the new repository")
	fl.EnumVarP(&o.link, "link", "", "", []string{"none", "mirror", "backup", "sync"}, "Link to leave to the remote after the import")
	fl.StringVarP(&o.include, "include", "", "", "Kinds of non-git data to import: comma-separated `kinds` of "+
		strings.Join(importKinds, ",")+", or \"none\"")
	fl.BoolVarP(&o.lfs, "lfs", "", false, "Also import the Git LFS objects")
	fl.StringVarP(&o.credential, "credential", "", "", "Saved remote credential to use, by `id or name`")
	fl.BoolVarP(&o.noWait, "no-wait", "", false, "Print the import id and exit without waiting for the import")
	cmdutil.AddJSONFlags(c, &o.exporter, importJSONFields)
	c.AddCommand(newImportStatus(f), newImportCancel(f))
	c.Run = func(c *cmdutil.Command, args []string) error {
		o.url = args[0]
		if len(args) > 1 {
			o.targetOwner, o.targetName = splitTarget(args[1])
			if o.owner != "" || o.name != "" {
				return cmdutil.FlagErrorf("give the target either as <owner/name> or with `--owner` and `--name`, not both")
			}
		} else {
			o.targetOwner, o.targetName = o.owner, o.name
		}
		return runImport(f, o)
	}
	return c
}

// splitTarget reads "owner/name" or "name".
func splitTarget(s string) (owner, name string) {
	if owner, name, ok := strings.Cut(s, "/"); ok {
		return owner, name
	}
	return "", s
}

// importKindsFlag turns --include into the request field: nil leaves the
// choice to the server (all the provider supports), an empty list asks for
// git data only.
func importKindsFlag(v string) ([]string, error) {
	v = strings.TrimSpace(v)
	switch strings.ToLower(v) {
	case "":
		return nil, nil
	case "none":
		return []string{}, nil
	}
	var out []string
	for _, k := range strings.Split(v, ",") {
		k = strings.ToLower(strings.TrimSpace(k))
		if k == "" {
			continue
		}
		ok := false
		for _, a := range importKinds {
			ok = ok || a == k
		}
		if !ok {
			return nil, cmdutil.FlagErrorf("unknown kind %q for `--include`; valid kinds are %s, or \"none\"", k, strings.Join(importKinds, ", "))
		}
		out = append(out, k)
	}
	return out, nil
}

func runImport(f *cmdutil.Factory, o *importOptions) error {
	if err := o.exporter.Validate(); err != nil {
		return err
	}
	n := 0
	for _, b := range []bool{o.public, o.private, o.internal} {
		if b {
			n++
		}
	}
	if n > 1 || (n == 1 && o.visibility != "") {
		return cmdutil.FlagErrorf("expected at most one of `--visibility`, `--public`, `--private`, or `--internal`")
	}
	visibility := o.visibility
	switch {
	case o.public:
		visibility = "public"
	case o.private:
		visibility = "private"
	case o.internal:
		visibility = "internal"
	}
	if o.forkOf != "" && o.upstream {
		return cmdutil.FlagErrorf("`--fork-of` and `--upstream` cannot be combined")
	}
	if o.forkOf != "" {
		if owner, name := splitTarget(o.forkOf); owner == "" || name == "" || strings.Contains(name, "/") {
			return cmdutil.FlagErrorf("invalid value %q for `--fork-of`: expected the form owner/name", o.forkOf)
		}
	}
	include, err := importKindsFlag(o.include)
	if err != nil {
		return err
	}
	if strings.TrimSpace(o.url) == "" {
		return cmdutil.FlagErrorf("a remote URL is required")
	}

	host, err := f.DefaultHost()
	if err != nil {
		return err
	}
	client, err := f.Client(host)
	if err != nil {
		return err
	}
	ios := f.IO

	credentialID := ""
	if o.credential != "" {
		if credentialID, err = resolveCredential(client, o.credential, o.targetOwner); err != nil {
			return err
		}
	}

	mode, parent := "", ""
	switch {
	case o.forkOf != "":
		mode, parent = "fork", o.forkOf
	case o.upstream:
		mode = "upstream"
	default:
		if mode, parent, err = proposeFork(f, client, o, credentialID); err != nil {
			return err
		}
	}

	body := map[string]any{"url": o.url}
	set := func(k, v string) {
		if v != "" {
			body[k] = v
		}
	}
	set("owner", o.targetOwner)
	set("name", o.targetName)
	set("description", o.description)
	set("visibility", visibility)
	set("mode", mode)
	set("parent", parent)
	set("link", o.link)
	set("credentialId", credentialID)
	if include != nil {
		body["include"] = include
	}
	if o.lfs {
		body["lfs"] = true
	}
	var imp importState
	if err := client.V1(http.MethodPost, "imports", body, &imp); err != nil {
		return importError(err)
	}

	if o.noWait {
		return reportStarted(f, &o.exporter, &imp)
	}
	if ios.IsStderrTTY() {
		fmt.Fprintf(ios.ErrOut, "Importing %s from %s (import %s); Ctrl-C stops waiting, the import goes on\n",
			imp.RepoFullName, imp.URL, imp.ID)
	}
	final, err := waitImport(f, client, &imp)
	if err != nil {
		return err
	}
	return reportFinished(f, host, &o.exporter, final)
}

// proposeFork asks the server whether the remote is a fork of something
// that is already here. On a terminal the user decides; otherwise a hint is
// printed and the import stays independent. It returns the mode and the
// parent to send ("" when the import is independent).
func proposeFork(f *cmdutil.Factory, client *api.Client, o *importOptions, credentialID string) (mode, parent string, err error) {
	req := map[string]any{"url": o.url}
	if o.targetOwner != "" {
		req["owner"] = o.targetOwner
	}
	if credentialID != "" {
		req["credentialId"] = credentialID
	}
	var pv importPreview
	if err := client.V1(http.MethodPost, "imports/preview", req, &pv); err != nil {
		return "", "", importError(err)
	}
	ios := f.IO
	if pv.NeedsCredential {
		if credentialID != "" {
			return "", "", errors.New("the remote refused the credential: check it, or pass another one with `--credential`")
		}
		return "", "", errors.New("the remote asks for credentials: pass a credential saved on the server with `--credential <id or name>`")
	}
	if len(pv.ForkOf) == 0 {
		return "", "", nil
	}
	parentName := pv.ParentURL
	if parentName == "" {
		parentName = "another repository"
	}
	if !ios.CanPrompt() {
		fmt.Fprintf(ios.ErrOut, "hint: %s is a fork of %s, which is here as %s; pass `--fork-of %s` to import it as a fork\n",
			o.url, parentName, pv.ForkOf[0].FullName, pv.ForkOf[0].FullName)
		return "", "", nil
	}
	p := &cmdutil.Prompter{IO: ios}
	if len(pv.ForkOf) == 1 {
		c := pv.ForkOf[0]
		ok, err := p.Confirm(fmt.Sprintf("%s is a fork of %s (%s here). Create it as a fork of %s?", o.url, parentName, c.Via, c.FullName), true)
		if err != nil || !ok {
			return "", "", err
		}
		return "fork", c.FullName, nil
	}
	opts := make([]string, 0, len(pv.ForkOf)+1)
	for _, c := range pv.ForkOf {
		opts = append(opts, fmt.Sprintf("Fork of %s (%s)", c.FullName, c.Via))
	}
	opts = append(opts, "Import as an independent repository")
	i, err := p.Select(fmt.Sprintf("%s is a fork of %s. How should it be imported?", o.url, parentName), 0, opts)
	if err != nil || i == len(pv.ForkOf) {
		return "", "", err
	}
	return "fork", pv.ForkOf[i].FullName, nil
}

// resolveCredential turns an id or a name into the id of a saved remote
// credential. Names are looked up among the credentials of owner, then
// among those of the caller.
func resolveCredential(client *api.Client, ref, owner string) (string, error) {
	if uuidRE.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	owners := []string{owner}
	if owner != "" {
		owners = append(owners, "")
	}
	for _, ow := range owners {
		p := "remote-credentials"
		if ow != "" {
			p += "?owner=" + url.QueryEscape(ow)
		}
		var list []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := client.V1(http.MethodGet, p, nil, &list); err != nil {
			return "", importError(err)
		}
		for _, c := range list {
			if strings.EqualFold(c.Name, ref) {
				return c.ID, nil
			}
		}
	}
	return "", fmt.Errorf("no saved remote credential named %q: pass its id, or save one on the server first", ref)
}

// importError reports a missing route as an unsupported feature; the other
// errors are the problem+json answers of the server.
func importError(err error) error {
	var he *api.HTTPError
	if errors.As(err, &he) && he.StatusCode == http.StatusNotFound && !he.Problem {
		return cmdutil.Unsupported(importUnsupport, importsEndpoint)
	}
	return err
}

// waitImport polls the import until it ends, printing a progress line to
// stderr whenever its status or step changes.
func waitImport(f *cmdutil.Factory, client *api.Client, imp *importState) (*importState, error) {
	ios := f.IO
	last, failures := "", 0
	cur := imp
	for {
		if line := progressLine(cur); line != last {
			last = line
			fmt.Fprintln(ios.ErrOut, line)
		}
		if cur.finished() {
			return cur, nil
		}
		time.Sleep(pollInterval)
		var next importState
		if err := client.V1(http.MethodGet, "imports/"+url.PathEscape(imp.ID), nil, &next); err != nil {
			var he *api.HTTPError
			// A hiccup of the network or of the server must not lose track
			// of an import that keeps running.
			if failures++; failures >= 3 || (errors.As(err, &he) && he.StatusCode < 500) {
				return nil, fmt.Errorf("%w (the import %s may still be running: eg repo import status %s)", err, imp.ID, imp.ID)
			}
			continue
		}
		failures, cur = 0, &next
	}
}

var importSteps = map[string]string{
	"git":      "fetching branches and tags",
	"fork":     "creating the fork",
	"upstream": "setting up the upstream",
	"link":     "linking the remote",
	"metadata": "importing issues, pull requests and releases",
	"reparent": "linking to the parent repository",
}

func progressLine(i *importState) string {
	step := ""
	if s := importSteps[i.Step]; s != "" {
		step = ": " + s
	} else if i.Step != "" {
		step = ": " + i.Step
	}
	switch i.Status {
	case "pending":
		return "- " + i.RepoFullName + ": waiting to start"
	case "running":
		return "- " + i.RepoFullName + ": running" + step
	case "done":
		return "- " + i.RepoFullName + ": done"
	case "cancelled":
		return "- " + i.RepoFullName + ": cancelled"
	default:
		return "- " + i.RepoFullName + ": " + i.Status + step
	}
}

func printNotes(f *cmdutil.Factory, i *importState) {
	for _, n := range i.Notes {
		fmt.Fprintf(f.IO.ErrOut, "note: %s\n", n)
	}
}

func reportStarted(f *cmdutil.Factory, e *cmdutil.Exporter, imp *importState) error {
	ios := f.IO
	if e.Enabled() {
		return e.Write(ios, e.Pick(imp.exportFields()))
	}
	if ios.IsStdoutTTY() {
		cs := ios.ColorScheme()
		fmt.Fprintf(ios.Out, "%s Import of %s started (id %s)\n  Follow it with: eg repo import status %s\n",
			cs.SuccessIcon(), imp.RepoFullName, imp.ID, imp.ID)
		return nil
	}
	fmt.Fprintln(ios.Out, imp.ID)
	return nil
}

func reportFinished(f *cmdutil.Factory, host string, e *cmdutil.Exporter, imp *importState) error {
	ios := f.IO
	cs := ios.ColorScheme()
	printNotes(f, imp)
	if e.Enabled() {
		if err := e.Write(ios, e.Pick(imp.exportFields())); err != nil {
			return err
		}
	}
	switch imp.Status {
	case "done":
		if e.Enabled() {
			return nil
		}
		web := ""
		if r, err := ghrepo.FromFullName(imp.RepoFullName, host); err == nil {
			web = f.WebURL(r, "")
		}
		if ios.IsStdoutTTY() {
			fmt.Fprintf(ios.Out, "%s Imported %s\n  %s\n", cs.SuccessIcon(), imp.RepoFullName, web)
		} else {
			fmt.Fprintln(ios.Out, web)
		}
		return nil
	case "cancelled":
		return fmt.Errorf("the import of %s was cancelled", imp.RepoFullName)
	}
	msg := imp.LastError
	if msg == "" {
		msg = "unknown error"
	}
	return fmt.Errorf("the import of %s failed: %s", imp.RepoFullName, msg)
}

// ---- eg repo import status / cancel ----

func checkImportID(arg string) error {
	if !uuidRE.MatchString(arg) {
		return cmdutil.FlagErrorf("invalid import id %q: expected the id printed by `eg repo import`", arg)
	}
	return nil
}

func newImportStatus(f *cmdutil.Factory) *cmdutil.Command {
	var exporter cmdutil.Exporter
	c := &cmdutil.Command{
		Use:   "status <id|owner/name>",
		Short: "Show the state of an import",
		Long: `Show the state of an import started with eg repo import: its status, the
step it has reached, the notes of the server and, if it failed, the error.

The argument is the import id or the new repository as owner/name (its last
import).`,
		Example: `$ eg repo import status 5f0c9b1e-2d4a-4c5e-9a43-0e7d2b1c8f10
$ eg repo import status my-org/cli --json status,step,lastError`,
		Flags: cmdutil.NewFlagSet("status"),
		Args:  cmdutil.ExactArgs(1, "an import id or owner/name is required"),
	}
	cmdutil.AddJSONFlags(c, &exporter, importJSONFields)
	c.Run = func(_ *cmdutil.Command, args []string) error {
		if err := exporter.Validate(); err != nil {
			return err
		}
		p := ""
		if strings.Contains(args[0], "/") {
			owner, name := splitTarget(args[0])
			if owner == "" || name == "" || strings.Contains(name, "/") {
				return cmdutil.FlagErrorf("invalid repository %q: expected the form owner/name", args[0])
			}
			p = "repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/import"
		} else {
			if err := checkImportID(args[0]); err != nil {
				return err
			}
			p = "imports/" + url.PathEscape(strings.ToLower(args[0]))
		}
		host, err := f.DefaultHost()
		if err != nil {
			return err
		}
		client, err := f.Client(host)
		if err != nil {
			return err
		}
		var imp importState
		if err := client.V1(http.MethodGet, p, nil, &imp); err != nil {
			return importError(err)
		}
		if exporter.Enabled() {
			return exporter.Write(f.IO, exporter.Pick(imp.exportFields()))
		}
		printImport(f, &imp)
		return nil
	}
	return c
}

func printImport(f *cmdutil.Factory, i *importState) {
	ios := f.IO
	cs := ios.ColorScheme()
	status := i.Status
	switch i.Status {
	case "done":
		status = cs.Green(status)
	case "error":
		status = cs.Red(status)
	case "cancelled":
		status = cs.Gray(status)
	}
	if i.Step != "" && !i.finished() {
		status += " (" + i.Step + ")"
	}
	rows := [][2]string{
		{"id", i.ID}, {"repository", i.RepoFullName}, {"url", i.URL}, {"provider", i.Provider},
		{"mode", i.Mode}, {"link", i.Link}, {"include", strings.Join(i.Include, ",")},
		{"lfs", fmt.Sprint(i.LFS)}, {"status", status}, {"error", i.LastError},
		{"created", i.CreatedAt}, {"started", i.StartedAt}, {"finished", i.FinishedAt},
	}
	for _, r := range rows {
		if r[1] == "" {
			continue
		}
		if ios.IsStdoutTTY() {
			fmt.Fprintf(ios.Out, "%s %s\n", cs.Bold(r[0]+":"), r[1])
		} else {
			fmt.Fprintf(ios.Out, "%s:\t%s\n", r[0], r[1])
		}
	}
	printNotes(f, i)
}

func newImportCancel(f *cmdutil.Factory) *cmdutil.Command {
	c := &cmdutil.Command{
		Use:   "cancel <id>",
		Short: "Cancel a pending or running import",
		Long: `Cancel an import that is pending or running. What it already wrote stays in
the new repository; delete the repository with eg repo delete if you do not
want it.`,
		Example: `$ eg repo import cancel 5f0c9b1e-2d4a-4c5e-9a43-0e7d2b1c8f10`,
		Flags:   cmdutil.NewFlagSet("cancel"),
		Args:    cmdutil.ExactArgs(1, "an import id is required"),
	}
	c.Run = func(_ *cmdutil.Command, args []string) error {
		if err := checkImportID(args[0]); err != nil {
			return err
		}
		host, err := f.DefaultHost()
		if err != nil {
			return err
		}
		client, err := f.Client(host)
		if err != nil {
			return err
		}
		id := strings.ToLower(args[0])
		if err := client.V1(http.MethodDelete, "imports/"+url.PathEscape(id), nil, nil); err != nil {
			return importError(err)
		}
		if ios := f.IO; ios.IsStdoutTTY() {
			fmt.Fprintf(ios.Out, "%s Cancelled import %s\n", ios.ColorScheme().SuccessIcon(), id)
		}
		return nil
	}
	return c
}
