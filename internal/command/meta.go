package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/infrabay/peopleforce-cli/internal/agentdocs"
	"github.com/infrabay/peopleforce-cli/internal/config"
	"github.com/infrabay/peopleforce-cli/internal/envelope"
	"github.com/infrabay/peopleforce-cli/internal/httpx"
	"github.com/infrabay/peopleforce-cli/internal/output"
	"github.com/infrabay/peopleforce-cli/internal/registry"
)

// renderValue emits a meta-command payload through the same output pipeline
// as API responses, so --jq/--fields/--output and the {"data": ...} contract
// apply uniformly.
func renderValue(app *App, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return output.Render(app.Stdout, envelope.Normalized{Data: data}, app.outputOptions())
}

func newAuthCommand(app *App, api *apiVersion) *cobra.Command {
	auth := newGroup("auth", "Configure and verify API credentials")

	login := &cobra.Command{
		Use:   "login --api-key <key>",
		Short: "Save " + api.aKey + " to the config file",
		Long: `Saves the key into the selected profile of the config file
(` + "$XDG_CONFIG_HOME/peopleforce/config.toml" + `). Non-interactive by design:
the key is passed via the global --api-key flag, or read from stdin with
--api-key - so it never appears in argv (where ps and CI logs can see it).`,
		Example: strings.NewReplacer("{{LOGIN}}", api.creds.Login, "{{ENTRY}}", api.passEntry).Replace(`  {{LOGIN}} --api-key "$KEY"
  pass show {{ENTRY}} | {{LOGIN}} --api-key -
  {{LOGIN}} --api-key "$KEY" --profile staging`),
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			key, err := app.apiKeyFlag()
			if err != nil {
				return err
			}
			if key == "" {
				return usageErr("--api-key is required (use --api-key - to read it from stdin)")
			}
			// Saved, it would make every later command fail.
			if err := config.CheckURL(app.flagAPIURL); err != nil {
				return usageErr("%v", err)
			}
			if app.dryRun {
				// Preview only: nothing is loaded or written, and the key
				// itself is never echoed — just whether one was supplied.
				path, _ := config.Path()
				preview := map[string]any{
					"dry_run":     true,
					"action":      "save profile",
					"profile":     app.profileName(),
					"config_path": path,
					"api_key":     "(set)",
				}
				if app.flagAPIURL != "" {
					preview["api_url"] = app.flagAPIURL
				}
				enc := json.NewEncoder(app.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(preview)
			}
			cfg, err := config.Load()
			if err != nil {
				return usageErr("%v", err)
			}
			if cfg.Profiles == nil {
				cfg.Profiles = map[string]config.Profile{}
			}
			// The key must land in the profile that resolution will read back.
			profile := app.profileName()
			p := cfg.Profiles[profile]
			keyField, urlField := app.api.creds.Fields(&p)
			*keyField = key
			if app.flagAPIURL != "" {
				*urlField = app.flagAPIURL
			}
			cfg.Profiles[profile] = p
			if err := config.Save(cfg); err != nil {
				return usageErr("saving config: %v", err)
			}
			path, _ := config.Path()
			fmt.Fprintf(app.Stderr, "saved profile %q to %s\n", profile, path)
			return nil
		},
	}

	status := &cobra.Command{
		Use:   "status",
		Short: "Report where credentials come from and whether they work",
		Long: `Prints the resolved credential source (flag > env > config file) and
probes the API with a cheap request. Exit code 0 when authenticated,
3 when the key is missing or rejected, 2 when the config file itself cannot
be read, 8 when the API cannot be reached, and otherwise the probe's own
code (4 usually means a wrong --api-url / ` + api.creds.EnvURL + `, 6 rate limit,
7 server error or an answer that is not JSON) — agents use this to
self-diagnose.
The JSON envelope is emitted in every case; an unreadable config reports
"config_error" and an unreachable API "probe_error", both with
"authenticated": false.` + api.statusNote,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := app.resolveConfig()
			if err != nil {
				// This is the command agents run to find out what is wrong, so
				// it must stay machine-readable exactly when the config is the
				// thing that is wrong.
				if renderErr := renderValue(app, map[string]any{
					"profile":        app.profileName(),
					"api_key_source": "unknown",
					"authenticated":  false,
					"config_error":   err.Error(),
				}); renderErr != nil {
					return renderErr
				}
				return err
			}
			result := map[string]any{
				"profile":        r.Profile,
				"api_key_source": r.APIKeySource,
				"api_url":        app.baseURL(r.APIURL),
				"api_url_source": r.APIURLSource,
			}

			var probeErr *ExitError
			if r.APIKey == "" {
				result["authenticated"] = false
				probeErr = &ExitError{Code: ExitAuth, Type: "auth",
					Message: "no " + app.api.keyName + " configured: set " + app.api.creds.EnvKey + " or run `" + app.api.creds.Login + "`" + app.v4KeyHint()}
			} else {
				client, err := app.client()
				if err != nil {
					return err
				}
				resp, err := client.Do(context.Background(), httpx.Request{Method: "GET", Path: app.api.probe})
				if err != nil {
					// Same promise as the config-error path: the envelope is
					// emitted even when the probe cannot reach the API. The
					// transport error is a URL and an OS message, never the key.
					result["authenticated"] = false
					result["probe_error"] = err.Error()
					if renderErr := renderValue(app, result); renderErr != nil {
						return renderErr
					}
					return app.wrapTransport(err)
				}
				result["probe_status"] = resp.Status
				ok := resp.Status >= 200 && resp.Status <= 299
				// A proxy or a login page answers 200 to any key.
				notAPI := ok && !json.Valid(resp.Body)
				result["authenticated"] = ok && !notAPI
				switch {
				case notAPI:
					// No excerpt of the body, which may repeat the key, and no
					// URL, which may hold a proxy password.
					probeErr = &ExitError{Code: ExitServer, Type: "server", Status: resp.Status,
						Message: fmt.Sprintf("the answer (HTTP %d) is not JSON, so the key was not checked; a proxy or a wrong api_url can cause this", resp.Status)}
				case app.api == &apiV4 && ok:
					app.probePeople(client, result)
				case app.api == &apiV4:
					probeErr = app.classifyResponse(resp)
					if resp.Status == 404 { // roles cannot hide the probe's list
						probeErr.Message = "not found (HTTP 404): check the v4 API URL, api_url in the output"
					}
					probeErr.Message += fmt.Sprintf(" (key source: %s)", r.APIKeySource)
				case resp.Status == 401:
					probeErr = &ExitError{Code: ExitAuth, Type: "auth", Status: resp.Status,
						Message: fmt.Sprintf("API key missing or invalid (HTTP 401), source: %s; %s", r.APIKeySource, serviceKeyNote)}
				case resp.Status == 403:
					probeErr = &ExitError{Code: ExitAuth, Type: "auth", Status: resp.Status,
						Message: fmt.Sprintf("API key recognized but access denied (HTTP 403), source: %s — "+
							"check that API access is enabled for this key and that your IP is in the PeopleForce allowlist",
							r.APIKeySource)}
				case !ok:
					// Probe failed for a non-auth reason (5xx, network path
					// issue) — exit non-zero so agents don't read "ok".
					probeErr = app.classifyResponse(resp)
				}
			}

			if err := renderValue(app, result); err != nil {
				return err
			}
			if probeErr != nil {
				return probeErr
			}
			return nil
		},
	}

	auth.AddCommand(login, status)
	return auth
}

func newConfigCommand(app *App) *cobra.Command {
	cfgCmd := newGroup("config", "Manage the config file")
	cfgCmd.AddCommand(&cobra.Command{
		Use:   "path",
		Short: "Print the config file location",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, err := config.Path()
			if err != nil {
				return err
			}
			fmt.Fprintln(app.Stdout, p)
			return nil
		},
	})
	return cfgCmd
}

// commandInfo is the JSON shape of the full-tree dump — the one-call
// onboarding surface for agents.
type commandInfo struct {
	Name        string        `json:"name"`
	Path        string        `json:"path"`
	Short       string        `json:"short,omitempty"`
	Use         string        `json:"use,omitempty"`
	Examples    string        `json:"examples,omitempty"`
	Flags       []flagInfo    `json:"flags,omitempty"`
	Subcommands []commandInfo `json:"subcommands,omitempty"`
}

type flagInfo struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Default string `json:"default,omitempty"`
	Usage   string `json:"usage,omitempty"`
}

func (c *commandInfo) addFlag(f *pflag.Flag) {
	c.Flags = append(c.Flags, flagInfo{
		Name: f.Name, Type: f.Value.Type(), Default: f.DefValue, Usage: f.Usage,
	})
}

func newCommandsCommand(app *App, root *cobra.Command, path string) *cobra.Command {
	return &cobra.Command{
		Use:   "commands",
		Short: "Dump the entire command tree as JSON (agent onboarding, one call)",
		Long: `Prints every command, flag, and example in one JSON document so an agent
can learn the full CLI surface in a single call instead of many --help round-trips.

` + "`peopleforce commands`" + ` leaves out the commands under ` + "`peopleforce v4`" + `, which need a
different key; ` + "`peopleforce v4 commands`" + ` prints those.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			tree := dumpCommand(root, path)
			// The global flags, which a dump of the v4 tree alone would lack.
			root.InheritedFlags().VisitAll(tree.addFlag)
			return renderValue(app, tree)
		},
	}
}

func dumpCommand(c *cobra.Command, path string) commandInfo {
	info := commandInfo{
		Name:     c.Name(),
		Path:     path,
		Short:    c.Short,
		Use:      c.Use,
		Examples: c.Example,
	}
	c.LocalFlags().VisitAll(info.addFlag)
	for _, sub := range c.Commands() {
		if sub.Hidden || sub.Name() == "help" || sub.Name() == "completion" {
			continue
		}
		if sub.Name() == "v4" { // has its own dump
			info.Subcommands = append(info.Subcommands, commandInfo{Name: "v4", Path: path + " v4", Short: sub.Short, Use: sub.Use})
			continue
		}
		info.Subcommands = append(info.Subcommands, dumpCommand(sub, path+" "+sub.Name()))
	}
	return info
}

func newSkillCommand(app *App) *cobra.Command {
	var global bool
	var agent string
	skill := newGroup("skill", "Agent onboarding files")
	install := &cobra.Command{
		Use:   "install",
		Short: "Install the Agent Skill describing this CLI",
		Long: `Writes the peopleforce Agent Skill (SKILL.md) where a coding agent discovers
it, so the agent knows how to drive this CLI: auth, output contract, exit
codes, and common recipes. The skill matches this binary's version.

  --agent claude   .claude/skills/peopleforce/   (Claude Code; the default)
  --agent codex    .agents/skills/peopleforce/   (Codex and other tools that
                                                  read the shared .agents dir)
  --agent all      both

The directory is relative to the current project, or to your home directory
with --global.

To install the skill without this binary, see the README: Claude Code users
can add it as a plugin, and ` + "`npx skills add infrabay/peopleforce-cli`" + `
installs it for most other agents.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var targets [][]string
			switch agent {
			case "claude":
				targets = [][]string{{".claude", "skills", "peopleforce"}}
			case "codex":
				targets = [][]string{{".agents", "skills", "peopleforce"}}
			case "all":
				targets = [][]string{{".claude", "skills", "peopleforce"}, {".agents", "skills", "peopleforce"}}
			default:
				return usageErr("--agent must be claude, codex or all, not %q", agent)
			}
			anchor := "."
			if global {
				home, err := os.UserHomeDir()
				if err != nil {
					return err
				}
				anchor = home
			}
			for _, sub := range targets {
				// Only a project directory can come from someone else's
				// repository. The home directory is the user's own, and
				// tools such as `npx skills` routinely make ~/.claude/skills
				// a symlink to ~/.agents/skills, so --global follows links.
				dest, err := installSkill(anchor, sub, !global, app.dryRun)
				if err != nil {
					return err
				}
				if app.dryRun {
					fmt.Fprintf(app.Stderr, "dry run: would install %s\n", dest)
				} else {
					fmt.Fprintf(app.Stderr, "installed %s\n", dest)
				}
			}
			return nil
		},
	}
	install.Flags().BoolVar(&global, "global", false, "install under your home directory instead of the current project")
	install.Flags().StringVar(&agent, "agent", "claude", "which agent to install for: claude, codex or all")
	skill.AddCommand(install)
	return skill
}

// installSkill writes SKILL.md to <anchor>/<sub...>/, creating the
// directories it needs. With dryRun it runs the same checks (so a dry run
// reports the refusal a real run would) but creates nothing and returns the
// path it would write.
//
// In a project (strict), the path below the anchor is fixed and a cloned
// repo can carry a symlink at any step of it: .claude/skills/peopleforce ->
// ~/.config/fish, or SKILL.md -> ~/.zshrc. Following one would let the repo
// pick the file this overwrites, so every component is Lstat'ed and a symlink
// is refused rather than traversed. On unix the final open also carries
// O_NOFOLLOW, closing the window between that check and the open.
func installSkill(anchor string, sub []string, strict, dryRun bool) (string, error) {
	dir := filepath.Join(append([]string{anchor}, sub...)...)
	if !strict {
		if dryRun {
			return filepath.Join(dir, "SKILL.md"), nil
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
		dest := filepath.Join(dir, "SKILL.md")
		if err := os.WriteFile(dest, []byte(agentdocs.SkillMD), 0o644); err != nil {
			return "", err
		}
		return dest, nil
	}
	dir = anchor
	for _, part := range sub {
		dir = filepath.Join(dir, part)
		fi, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if dryRun {
				continue
			}
			if err := os.Mkdir(dir, 0o755); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		case fi.Mode()&fs.ModeSymlink != 0:
			return "", usageErr("%s is a symlink; refusing to write through it", dir)
		case !fi.IsDir():
			return "", usageErr("%s exists and is not a directory", dir)
		}
	}
	dest := filepath.Join(dir, "SKILL.md")
	if fi, err := os.Lstat(dest); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return "", usageErr("%s is a symlink; refusing to write through it", dest)
	}
	if dryRun {
		return dest, nil
	}
	f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|oNoFollow, 0o644)
	if err != nil {
		if isSymlinkLoop(err) {
			return "", usageErr("%s is a symlink; refusing to write through it", dest)
		}
		return "", err
	}
	if _, err := f.WriteString(agentdocs.SkillMD); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return dest, nil
}

func newAgentsMDCommand(app *App) *cobra.Command {
	return &cobra.Command{
		Use:   "agents-md",
		Short: "Print an AGENTS.md snippet describing this CLI",
		Long:  "Prints a snippet to paste into a repository's AGENTS.md (or CLAUDE.md) so coding agents know this CLI exists and how to call it.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			fmt.Fprint(app.Stdout, agentdocs.AgentsMD)
			return nil
		},
	}
}

func newVersionCommand(app *App) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version and spec info",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return renderValue(app, map[string]any{
				"version":       Version,
				"commit":        Commit,
				"spec_title":    registry.Info.SpecTitle,
				"spec_version":  registry.Info.SpecVersion,
				"operations":    registry.Info.OpCount,
				"v4_operations": registry.InfoV4.OpCount,
			})
		},
	}
}
