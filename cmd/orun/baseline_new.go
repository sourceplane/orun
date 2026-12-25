package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	yaml "gopkg.in/yaml.v3"

	"github.com/sourceplane/orun/internal/actions"
	"github.com/sourceplane/orun/internal/remotestate"
	"github.com/sourceplane/orun/internal/scaffold"
)

// `orun baseline new --local` — build a registered baseline from its own
// source, on this machine (orun-bootstrap-engine BE-O7b).
//
// # What this verb is
//
// Three facts, composed: the registry says WHERE a baseline lives (repo) and
// WHICH COMMIT is published (tag); its manifest says WHICH DOCUMENT inside
// that tree is the build; and `orun new` places that document's phases. Before
// this, an operator held all three and had to join them by hand — clone at the
// tag, know the manifest's path, read a key out of it, then invoke `orun new`
// with the right file. Every step of that is a fact the platform already
// publishes, which is why the join belongs here.
//
// # Why the manifest and not a convention
//
// `blueprint.yaml` is what every registered row but one names, and
// `stratus-coolify` is that one: two rows over a single tree, each with its own
// manifest. A convention would serve the Azure contract to a Coolify build —
// a substitution that has actually happened on the platform side, with the
// agent brief. So the path comes from the row (orun-cloud BE-K1f) and the
// build document comes from the manifest at that path (BE-K1e).

// buildDocument reads `spec.bootstrap.blueprint` out of a baseline manifest and
// returns it as a repo-relative path.
//
// This deliberately reads ONE key rather than parsing the manifest, because
// this binary is not the manifest's reader — orun-cloud's parser is, and a
// second implementation of a contract is a second thing to keep true. What it
// does duplicate is the SAFETY rule, because a path that escapes the checkout
// is not a contract question: this value names a file this process is about to
// read and place from, so it is validated here whatever anyone else did.
func buildDocument(manifest []byte, manifestPath string) (string, error) {
	var doc struct {
		Spec struct {
			Bootstrap struct {
				Blueprint string `yaml:"blueprint"`
			} `yaml:"bootstrap"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(manifest, &doc); err != nil {
		return "", fmt.Errorf("reading %s: %w", manifestPath, err)
	}
	rel := strings.TrimSpace(doc.Spec.Bootstrap.Blueprint)
	if rel == "" {
		return "", fmt.Errorf(
			"%s declares no spec.bootstrap.blueprint, so nothing names the document to place.\n"+
				"A baseline with a shell layer is run through its umbrella and is not buildable this way;\n"+
				"a blueprint-driven one must name its build document (orun-cloud BE-K1e)", manifestPath)
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") {
		return "", fmt.Errorf("%s: spec.bootstrap.blueprint %q must be repo-relative", manifestPath, rel)
	}
	// Cleaned first, so `a/../../etc/passwd` is caught as the `..` it resolves
	// to rather than passing a prefix check on its literal text.
	clean := filepath.Clean(rel)
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s: spec.bootstrap.blueprint %q must not escape the repo", manifestPath, rel)
	}
	return clean, nil
}

// fetchBaselineSource clones a baseline's repo at the registry's pinned tag.
//
// A seam, not indirection: it is the one step of this verb that reaches the
// network, so a test can drive everything around it without one. The real
// implementation is orun's own git source resolver, so a baseline fetched here
// and a `kind: git` source fetched during placement come down the same code
// path — shallow, tag-or-branch, pinned.
// gitRef is the resolver the seam dials through. A variable so a test can
// assert WHAT URL it is handed — the qualification below is the whole fix, and
// a test that only exercised the helper would pass with the seam still
// dialling the registry's unqualified `owner/name`.
var gitRef = scaffold.FetchGitRef

var fetchBaselineSource = func(repo, ref, workDir string) (string, error) {
	return gitRef(baselineCloneURL(repo), ref, workDir, "baseline")
}

// baselineCloneURL turns the registry's `sourceRepo` into something the git
// resolver can dial.
//
// THE TWO ARE NOT THE SAME SHAPE, and the gap cost a clean error message for
// every `--local` build:
//
//	✕ clone sourceplane/cirrus@baseline-v5: Get
//	  "https://sourceplane/cirrus/info/refs?service=git-upload-pack":
//	  dial tcp: lookup sourceplane: no such host
//
// `fetchGit` takes a bare HOST/path — `github.com/org/repo` — and prefixes
// `https://` when there is no scheme, which its own comment says. A registry
// row's `sourceRepo` is `owner/name` with no host at all, because GitHub is
// the registry's standing assumption: every platform read of a baseline goes
// to `raw.githubusercontent.com/<sourceRepo>/<tag>/…`, in the manifest door,
// the catalogue preflight and the publish check alike.
//
// So the qualification belongs HERE, where the registry's convention is
// already known, rather than in the general source resolver — a blueprint
// author writing `repo: gitlab.com/acme/x` is following `fetchGit`'s contract
// and must keep working.
func baselineCloneURL(sourceRepo string) string {
	repo := strings.TrimSpace(sourceRepo)
	if repo == "" {
		return repo
	}
	// Already dialable: a scheme, an scp-style remote, or a local path.
	if strings.Contains(repo, "://") || strings.HasPrefix(repo, "git@") {
		return repo
	}
	parts := strings.Split(repo, "/")
	// A leading segment with a dot is a HOST (`github.com/acme/x`,
	// `gitlab.com/acme/x`), which `fetchGit` already handles. Anything else
	// with exactly two segments is the registry's `owner/name`.
	if len(parts) == 2 && !strings.Contains(parts[0], ".") {
		return "github.com/" + repo
	}
	return repo
}

// readBuildDocument joins a checkout to the build document inside it.
func readBuildDocument(checkout, manifestPath string) (string, error) {
	if strings.TrimSpace(manifestPath) == "" {
		return "", fmt.Errorf(
			"the registry row names no manifestPath.\n" +
				"A platform older than orun-cloud BE-K1f does not serve it, and guessing the\n" +
				"convention is how a two-manifest baseline gets built from the wrong contract")
	}
	manifestAbs := filepath.Join(checkout, filepath.Clean(manifestPath))
	body, err := os.ReadFile(manifestAbs) //nolint:gosec // path is cleaned and joined under the checkout
	if err != nil {
		return "", fmt.Errorf("reading the manifest %s at the pinned tag: %w", manifestPath, err)
	}
	rel, err := buildDocument(body, manifestPath)
	if err != nil {
		return "", err
	}
	abs := filepath.Join(checkout, rel)
	if _, err := os.Stat(abs); err != nil {
		return "", fmt.Errorf(
			"%s names %s as the build document, and it is not in the tree at this tag: %w",
			manifestPath, rel, err)
	}
	return abs, nil
}

// newBaselineNewCommand builds a registered baseline, here or on the platform.
//
// TWO SHAPES, AND NEITHER IS THE DEFAULT. `--local` builds in a directory on
// this machine; `--via-platform` asks the platform to run it in a sandbox. They
// are different operations with different failure modes and different places
// to watch them — one writes to your disk, the other writes an entire product
// into a linked repository over about an hour — so exactly one must be named.
// A flag that silently picked would surprise somebody at the worst moment.
func newBaselineNewCommand() *cobra.Command {
	var (
		workspace   string
		backendURL  string
		from        string
		by          string
		local       bool
		viaPlatform bool
		repo        string
		repoLink    string
		profileID   string
		out         string
		sets        []string
		valuesFile  string
		runHooks    bool
		resume      bool
		redo        []string
		phase       string
		until       string
		progress    string
		keepWork    bool
	)
	cmd := &cobra.Command{
		Use:   "new [id[@tag]] (--local --out <dir> | --via-platform) [--from bst_…]",
		Short: "Build a registered baseline — here, or on the platform",
		Long: `Build a registered baseline, here or on the platform. Name one.

--local places it into --out on this machine. The registry says where the
baseline lives and which commit is published; its manifest says which document
inside that tree is the build; and this places that document's phases. Every
one of those is a fact the platform publishes, so joining them by hand — clone
at the tag, find the manifest, read a key out of it, invoke ` + "`orun new`" + ` — is work
nobody should repeat.

--via-platform asks the platform to build into a repository this workspace has
LINKED, in its own sandbox, and prints a session to watch. That writes an
entire product over about an hour — branches, merged pull requests, terraform
against a real cloud account — so the repository is resolved and printed before
anything starts, and an ambiguous one refuses rather than picks. Nothing about
it is decided here: the admin requirement, the paid gate, readiness, the
grounding and the one-build-per-repository lease all live on the server.

The repository defaults to this checkout's origin; --repo names another, and
--repo-link takes a repl_… id for the case where one repository has more than
one link.

The tag is the registry's, not yours: addressing ` + "`id@tag`" + ` that the registry has
since moved past RESOLVES to what it publishes now, and says so.

--from bst_… continues a bootstrap the console's Review step resolved. The
record carries the baseline at its tag, the repository, the inputs and the
connections, so nothing is typed twice: the id fills what the flags would, an
explicit flag still wins, and --set adds. The platform is told which door took it
(--by cli, the default, or --by agent for a coding agent running this).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case local && viaPlatform:
				return exitErr(2, "orun baseline new: --local and --via-platform are two different builds.\n"+
					"One writes into a directory here; the other writes an entire product into a linked\n"+
					"repository, on the platform, over about an hour. Name one.")
			case !local && !viaPlatform:
				return exitErr(2, "orun baseline new: name --local or --via-platform.\n"+
					"--local builds into --out on this machine. --via-platform asks the platform to build\n"+
					"into a repository this workspace has linked, and returns a session to watch.")
			}
			ctx := cmd.Context()
			address := ""
			if len(args) == 1 {
				address = args[0]
			}

			// THE BOOTSTRAP RECORD FILLS THE FLAGS. Review collected the
			// baseline, the repository, the inputs and the connections once;
			// `--from` reads that record by its handle so none of it is typed
			// again. An explicit flag still wins, and --set still adds.
			var (
				client  *remotestate.Client
				handoff *remotestate.BootstrapHandoff
			)
			if h := strings.TrimSpace(from); h != "" {
				if by != "cli" && by != "agent" {
					return exitErr(2, "orun baseline new: --by names the door this build comes through: cli (default) or agent")
				}
				var err error
				client, err = cloudClient(ctx, backendURL, workspace)
				if err != nil {
					return err
				}
				handoff, err = client.GetBootstrapHandoff(ctx, client.Scope().OrgID, h)
				if err != nil {
					// Verbatim: the platform says "not reached Review" or
					// "connect cloudflare", and either beats "handoff failed".
					return fmt.Errorf("orun baseline new --from %s: %w", h, err)
				}
				address, repo, repoLink, sets = applyHandoff(handoff, address, repo, repoLink, sets)
				scaffoldBootstrapInputs = handoff.Inputs
				if err := bindHandoffConnections(handoff); err != nil {
					return fmt.Errorf("orun baseline new --from %s: %w", h, err)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "continuing bootstrap %s: %s for %s\n", handoff.ID, address, handoff.Repo.FullName)
			} else if strings.TrimSpace(address) == "" {
				return exitErr(2, "orun baseline new: name a baseline (id or id@tag), or --from bst_… to continue\n"+
					"a bootstrap the console resolved.")
			}

			if viaPlatform {
				return runBaselineViaPlatform(cmd, address, platformBuildOpts{
					backendURL: backendURL,
					workspace:  workspace,
					repo:       repo,
					repoLink:   repoLink,
					profileID:  profileID,
					sets:       sets,
					valuesFile: valuesFile,
				})
			}
			if strings.TrimSpace(out) == "" {
				return exitErr(2, "orun baseline new: --out is required — it is where the product is placed")
			}
			var view *remotestate.BlueprintView
			if client != nil {
				var err error
				view, err = client.GetBlueprint(ctx, client.Scope().OrgID, address)
				if err != nil {
					return fmt.Errorf("orun baseline: %w", err)
				}
			} else {
				var err error
				view, err = resolveBlueprint(ctx, backendURL, workspace, address)
				if err != nil {
					return err
				}
			}
			b := view.Blueprint

			// READINESS IS A GATE, not a warning — for a build that runs to
			// the end (`localReadinessGate`).
			if err := localReadinessGate(cmd.ErrOrStderr(), view, until); err != nil {
				return err
			}

			if view.PinnedTagStale {
				fmt.Fprintf(cmd.ErrOrStderr(),
					"you asked for %s; the registry now publishes %s, and that is what this builds\n",
					view.PinnedTag, b.Tag)
			}

			// THE PLATFORM LEARNS WHICH DOOR TOOK IT, before anything is
			// fetched: the Overview then reads "continued from the orun CLI"
			// instead of inviting a second setup. First writer wins on the
			// server; a refusal here is a note, not a stop — the build is the
			// operator's to run either way.
			if handoff != nil {
				door, err := client.ContinueBootstrap(ctx, client.Scope().OrgID, handoff.ID, by)
				var apiErr *remotestate.APIError
				switch {
				case errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict:
					// THE LEASE. One build per repository, from any door: the
					// platform names who holds it, and this stops before a
					// single file is fetched. Verbatim — it says who and when.
					return exitErr(1, "orun baseline new: %v", err)
				case err != nil:
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not record that %s took bootstrap %s: %v\n", continuedByWord(by), handoff.ID, err)
				case door != by:
					fmt.Fprintf(cmd.ErrOrStderr(), "note: bootstrap %s was already continued by %s\n", handoff.ID, continuedByWord(door))
				}
				// The run reports under the bootstrap id (BH5): the platform
				// keeps one stream per bootstrap whichever door builds it, and
				// the run-level end it carries gives the repository back.
				scaffoldPlatformSink = scaffold.NewPlatformSink(
					buildEventPoster{client: client}, client.Scope().OrgID, handoff.ID,
					func(format string, args ...any) { fmt.Fprintf(cmd.ErrOrStderr(), format+"\n", args...) },
				)
			}

			work, err := os.MkdirTemp("", "orun-baseline-")
			if err != nil {
				return fmt.Errorf("orun baseline new: %w", err)
			}
			if keepWork {
				fmt.Fprintf(cmd.ErrOrStderr(), "baseline checkout kept at %s\n", work)
			} else {
				defer func() { _ = os.RemoveAll(work) }()
			}

			fmt.Fprintf(cmd.ErrOrStderr(), "fetching %s@%s\n", b.SourceRepo, b.Tag)
			checkout, err := fetchBaselineSource(b.SourceRepo, b.Tag, work)
			if err != nil {
				return fmt.Errorf("orun baseline new: %w", err)
			}
			doc, err := readBuildDocument(checkout, b.ManifestPath)
			if err != nil {
				return fmt.Errorf("orun baseline new: %w", err)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "building %s\n", filepath.Base(doc))

			// The SAME pipeline `orun new` runs. Not a parallel one: a second
			// path to place a blueprint is a second path to get placement
			// wrong, and every gate `orun new` carries — the two-parser output
			// check, the phase barrier, the requirement gate — is one this
			// build needs exactly as much.
			scaffoldBlueprint = doc
			scaffoldOut = out
			scaffoldSet = sets
			scaffoldValuesFile = valuesFile
			scaffoldRunHooks = runHooks
			scaffoldResume = resume
			scaffoldRedo = redo
			scaffoldPhase = phase
			scaffoldUntil = until
			scaffoldProgress = progress
			scaffoldStatus = false
			scaffoldJSON = false
			return runScaffoldNew(ctx)
		},
	}
	cmd.Flags().StringVar(&from, "from", "", "bst_… id of a bootstrap the console resolved; fills the baseline, repository and inputs")
	cmd.Flags().StringVar(&by, "by", "cli", "With --from: the door this build comes through, cli or agent — what the workspace's Overview reads")
	cmd.Flags().BoolVar(&local, "local", false, "Build here, from a checkout of the baseline at the registry's tag")
	cmd.Flags().BoolVar(&viaPlatform, "via-platform", false, "Ask the platform to build into a linked repository, and return a session to watch")
	cmd.Flags().StringVar(&repo, "repo", "", "owner/name to build into (--via-platform); defaults to this checkout's origin")
	cmd.Flags().StringVar(&repoLink, "repo-link", "", "repl_… id to build into, when one repository has more than one link")
	cmd.Flags().StringVar(&profileID, "profile", "", "no longer used: with --via-platform, the platform runs every build as its own profile")
	cmd.Flags().StringVar(&out, "out", "", "Output directory for the product (required with --local)")
	cmd.Flags().StringVar(&workspace, "workspace", "", "Workspace to resolve the baseline for")
	cmd.Flags().StringVar(&backendURL, "backend-url", "", "Backend URL")
	cmd.Flags().StringArrayVar(&sets, "set", nil, "Set a blueprint input as key=value (repeatable)")
	cmd.Flags().StringVar(&valuesFile, "values", "", "Path to a YAML values file feeding blueprint inputs")
	cmd.Flags().BoolVar(&runHooks, "run-hooks", false, "Execute the phases' hooks — the difference between placing files and bootstrapping a product")
	cmd.Flags().BoolVar(&resume, "resume", false, "Place every phase not already derived as done (within --phase or --until when one is given)")
	cmd.Flags().StringArrayVar(&redo, "redo", nil, "With --resume, place this phase again even though its files are in place (repeatable)")
	cmd.Flags().StringVar(&phase, "phase", "", "Place only this phase")
	cmd.Flags().StringVar(&until, "until", "", "Place every phase through this one; a build that stops skips the readiness gate, and may keep a late-bound input's placeholder")
	cmd.Flags().StringVar(&progress, "progress", "auto", "Progress rendering: auto | plain | verbose | json")
	cmd.Flags().BoolVar(&keepWork, "keep-checkout", false, "Keep the baseline checkout instead of removing it (debugging)")
	return cmd
}

// localReadinessGate decides whether a `--local` build may start with the
// providers this workspace has connected.
//
// READINESS IS A GATE, not a warning. A bootstrap that starts without its
// providers does not fail at the door; it fails thirty minutes in, having
// created a repo and half a product, and the operator reads a Cloudflare error
// instead of "you never connected Cloudflare". `baseline check` exists to ask
// this in advance, and this asks it again because the answer can change in
// between.
//
// EXCEPT FOR A BUILD THAT STOPS (orun-cloud saas-orun-work WA5). orun.work
// builds a code-only app for an account with no Cloudflare connection by
// stopping after the scaffold stage — `--until <phase>`, which the bootstrap
// driver passes from ORUN_BASELINE_UNTIL — and that stage needs GitHub alone,
// proven by the repository it lands in, never by a connection row (a managed
// repository has none). The registry's view carries no stages and reports the
// readiness of a FULL build, so it cannot say which providers the phases
// through <phase> use, and asking it here would refuse every code-only app
// the platform's door has just admitted. So `--until` skips the gate:
//
//   - on the platform, the door already checked readiness for exactly the
//     phases that will run (`until: scaffold` needs none, `until: live` all);
//   - run by hand, `--until` is the operator's explicit choice of where to
//     stop, and each phase still asks for what it needs as it starts
//     (`requires.probe`, e.g. `orun.doctor/check`), so a phase that does need
//     a missing provider waits or fails naming it — before it creates
//     anything.
//
// What is not connected is still said, so a hand-run stop is not a surprise.
// `--phase` keeps the gate: it is how the platform runs the live stage on its
// own, and orun cannot tell a scaffold phase from a live one. Without
// `--until` the gate is exactly what it always was.
func localReadinessGate(w io.Writer, view *remotestate.BlueprintView, until string) error {
	b := view.Blueprint
	if b.Readiness.IntegrationsReady {
		return nil
	}
	var missing []string
	for _, p := range b.Readiness.Integrations {
		if !p.Connected {
			missing = append(missing, p.Provider)
		}
	}
	if until = strings.TrimSpace(until); until != "" {
		if len(missing) > 0 {
			fmt.Fprintf(w, "note: %s %s not connected; building through %s without the readiness gate — a phase that needs %s says so when it starts\n",
				strings.Join(missing, ", "), pluralize(len(missing), "is", "are"), until, pluralize(len(missing), "it", "them"))
		}
		return nil
	}
	return exitErr(1, "orun baseline new: %s cannot be built by this workspace yet — %s %s not connected.\n"+
		"Connect in the console, then re-run. Nothing has been written.",
		b.ID, strings.Join(missing, ", "), pluralize(len(missing), "is", "are"))
}

// bindHandoffConnections exports the connections the bootstrap is BOUND to
// (one per provider, chosen at Review) as ORUN_CONNECTIONS. The inputs the
// record carries, the workers.dev subdomain among them, were read from those
// connections, so the credentials the hooks mint must come from them too:
// `orun.integrations/reconcile@v1` reads this when a hook pins no connection.
// A record that binds none leaves the environment as it is.
func bindHandoffConnections(handoff *remotestate.BootstrapHandoff) error {
	bound := actions.FormatBoundConnections(handoff.Connections)
	if bound == "" {
		return nil
	}
	return os.Setenv(actions.EnvBoundConnections, bound)
}

// applyHandoff fills what the flags would from a resolved bootstrap. Explicit
// flags win: a positional id keeps its own address, a named repository or
// link keeps it, and every --set rides after the record's inputs so it
// overrides per key. The record's inputs are also handed to the placement
// engine separately, which keeps only the ones the build document declares
// (the platform derives facts such as `apibaseurl` that a document need not
// declare) — here they are --set entries for the platform door, which
// accepts what the manifest accepts.
func applyHandoff(h *remotestate.BootstrapHandoff, address, repo, repoLink string, sets []string) (string, string, string, []string) {
	if strings.TrimSpace(address) == "" {
		address = h.Baseline.ID
		if tag := strings.TrimSpace(h.Baseline.Tag); tag != "" {
			address += "@" + tag
		}
	}
	if strings.TrimSpace(repo) == "" && strings.TrimSpace(repoLink) == "" {
		if strings.TrimSpace(h.Repo.LinkID) != "" {
			repoLink = h.Repo.LinkID
		} else {
			repo = h.Repo.FullName
		}
	}
	return address, repo, repoLink, sets
}

// continuedByWord is the Overview's word for a door, for the note above.
func continuedByWord(by string) string {
	switch by {
	case "cli":
		return "the orun CLI"
	case "agent":
		return "a coding agent"
	case "platform":
		return "a cloud session"
	default:
		return by
	}
}
