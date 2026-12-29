// Package cli builds the autodoc command tree, exposed as a reusable
// *cobra.Command so it can be run standalone or mounted under the umbrella
// `auto` binary as `auto doc`.
package cli

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/datadyne-io/autodoc/internal/commands"
	"github.com/datadyne-io/autodoc/internal/config"
	"github.com/datadyne-io/autodoc/internal/doctree"
	"github.com/datadyne-io/autodoc/internal/frontmatter"
	"github.com/mistakenot/auto-shared/update"
	"github.com/mistakenot/auto-shared/version"
	"github.com/spf13/cobra"
)

var jsonOutput bool

// NewRootCmd builds the full autodoc command tree rooted at `doc`.
func NewRootCmd() *cobra.Command {
	rootCmd := &cobra.Command{
		Use:   "doc",
		Short: "Documentation management for AI coding agents",
		Long:  "auto doc helps AI coding agents find, navigate and manage documentation in a repository.",
		// Errors are printed once by the caller (Execute or the umbrella
		// binary); a usage dump would bury the remediation hint.
		SilenceErrors: true,
		SilenceUsage:  true,
	}

	rootCmd.Version = version.Version
	rootCmd.PersistentFlags().BoolVar(&jsonOutput, "json", false, "Output in JSON format")

	rootCmd.AddCommand(
		newInitCmd(),
		newTreeCmd(),
		newStaleCmd(),
		newAgentsCmd(),
		newFixCmd(),
		newFixedCmd(),
		newGraphCmd(),
		newSearchCmd(),
		newQuickstartCmd(),
		newDocsCmd(),
		newDoctorCmd(),
		newUpdateCmd(),
	)

	return rootCmd
}

// Execute runs the autodoc command tree and returns a process exit code.
func Execute() int {
	if err := NewRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func loadConfig() (*config.Config, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	cfgPath := filepath.Join(cwd, config.DefaultConfigDir, config.DefaultConfigFile)
	cfg, err := config.LoadWithGlobal(cfgPath)
	if err != nil {
		return nil, "", err
	}
	return cfg, cwd, nil
}

func newInitCmd() *cobra.Command {
	var project bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize autodoc (global by default, --project for repo-local)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if project {
				cwd, err := os.Getwd()
				if err != nil {
					return err
				}
				return commands.InitProject(os.Stdout, cwd)
			}
			return commands.InitGlobal(os.Stdout)
		},
	}
	cmd.Flags().BoolVar(&project, "project", false, "Initialize project-local config in current directory")
	return cmd
}

func newTreeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "tree",
		Short: "Pretty-print all doc files with title and summary",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cwd, err := loadConfig()
			if err != nil {
				return err
			}
			entries, err := doctree.WalkRepo(cwd, cfg.DocsDir, cfg.Ignores...)
			if err != nil {
				return err
			}
			if jsonOutput {
				return commands.TreeOutputJSON(os.Stdout, entries)
			}
			commands.TreeOutput(os.Stdout, entries, ".")
			staleResult := commands.CheckStale(entries)
			staleCount := len(staleResult.StaleFiles)
			if staleCount > 0 {
				fmt.Fprintf(os.Stdout, "\n%d docs, %d stale\n", len(entries), staleCount)
			} else {
				fmt.Fprintf(os.Stdout, "\n%d docs\n", len(entries))
			}
			return nil
		},
	}
}

func newStaleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stale",
		Short: "List docs with incorrect or missing hashes, and count stale code-doc links",
		Long: `List docs whose hash does not match their content or that miss front matter
fields, in tree form, and count code-doc link issues (stale, orphaned or
malformed [autodoc(...)] tags and .autodoc files).

stale is a quick check; for one line per to-do with the action, run auto doc fix.

Exit codes: 0 = all clean, 1 = stale docs or link issues found (same with --json).
With --json, stdout is the array of stale docs; link issues are counted on stderr.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cwd, err := loadConfig()
			if err != nil {
				return err
			}
			entries, err := doctree.WalkRepo(cwd, cfg.DocsDir, cfg.Ignores...)
			if err != nil {
				return err
			}
			result := commands.CheckStale(entries)
			// Links are found with git ls-files; outside a git work tree
			// there is nothing to scan, as before.
			linkCount := 0
			if commands.InGitWorkTree(cwd) {
				links, err := commands.CollectLinkIssues(cwd, entries)
				if err != nil {
					return err
				}
				linkCount = len(links.Issues)
			}

			if jsonOutput {
				if err := commands.StaleOutputJSON(os.Stdout, result.StaleFiles); err != nil {
					return err
				}
			} else if !result.HasStale && linkCount == 0 {
				fmt.Println("No stale files found.")
			} else if result.HasStale {
				commands.StaleOutput(os.Stdout, entries, result.StaleFiles, ".")
			}
			if !result.HasStale && linkCount == 0 {
				return nil
			}
			if result.HasStale {
				fmt.Fprintf(os.Stderr, "\n%d stale file(s). Run `auto doc fix` to see instructions.\n", len(result.StaleFiles))
			}
			if linkCount > 0 {
				fmt.Fprintf(os.Stderr, "%d link issue(s); run auto doc fix for details\n", linkCount)
			}
			os.Exit(1)
			return nil
		},
	}
}

func newAgentsCmd() *cobra.Command {
	var fileFlag string
	cmd := &cobra.Command{
		Use:   "agents",
		Short: "Insert tree output into agent memory files",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cwd, err := loadConfig()
			if err != nil {
				return err
			}
			// The agent index excludes ephemeral planning trees (tasks,
			// experiments, ...) on top of the normal discovery ignores. These
			// extra patterns apply ONLY here, so tree/stale/fix/search still
			// track those docs for freshness.
			indexIgnores := append(append([]string{}, cfg.Ignores...), cfg.AgentIndexIgnores...)
			if fileFlag != "" {
				if err := commands.AgentsToFile(cwd, cfg.DocsDir, fileFlag, indexIgnores); err != nil {
					return err
				}
				if jsonOutput {
					return commands.WriteJSON(os.Stdout, []string{fileFlag})
				}
				fmt.Printf("Updated %s\n", fileFlag)
				return nil
			}
			updatedFiles, err := commands.AgentsWithResult(cwd, cfg.DocsDir, cfg.AgentFiles, indexIgnores)
			if err != nil {
				return err
			}
			if jsonOutput {
				return commands.WriteJSON(os.Stdout, updatedFiles)
			}
			fmt.Println("Agent files updated.")
			return nil
		},
	}
	cmd.Flags().StringVar(&fileFlag, "file", "", "write the doc index to this file instead of the default agent files")
	return cmd
}

func newFixCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "fix",
		Short: "List every doc and code-doc link issue, one line per to-do with its action",
		Long: `List every documentation and code-doc link issue as one self-contained line:
a label, the location and the action, e.g.

  DOC STALE   docs/other.md  → review title and summary against the content, then run: auto doc fixed docs/other.md
  LINK STALE  pkg/.autodoc:1  → review docs/other.md, then run: auto doc fixed pkg/.autodoc
  LINK STALE  src/greet.ts:1  → review docs/greeting.md, then hand-edit tag to [autodoc` + "(<id>@<doc hash>, <scope hash>)" + `] (do not run auto doc fixed on this file)

Lines survive grep, head and tail: grep STALE gives the whole to-do list, and
the last four lines are the counts, the workflow, what fixed accepts and a
pointer to the guide. Stale links are grouped by doc so each doc is reviewed
once. fix also assigns missing doc ids.

Workflow: ` + commands.WorkflowLine + `
` + commands.FixedAcceptsLine + `; inline tags are edited by hand.

Exit codes: 0 = clean (advisory folder link suggestions never fail), 1 = issues
found. The same with --json, whose entries carry repo-relative paths, action,
command (docs and .autodoc files) and new_tag (inline tags).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cwd, err := loadConfig()
			if err != nil {
				return err
			}
			if jsonOutput {
				result, err := commands.FixCollect(cwd, cfg.DocsDir, cfg.Ignores)
				if err != nil {
					return err
				}
				if err := commands.FixOutputJSON(os.Stdout, result); err != nil {
					return err
				}
				// Same exit code as text mode: 1 when issues exist.
				return result.Err()
			}
			return commands.Fix(os.Stdout, cwd, cfg.DocsDir, cfg.Parallelism, cfg.AgentFiles, cfg.Ignores)
		},
	}
}

func newGraphCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "graph",
		Short: "Show connections between documents and code files",
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, cwd, err := loadConfig()
			if err != nil {
				return err
			}
			graph, err := commands.BuildGraph(cwd, cfg.DocsDir, cfg.Ignores)
			if err != nil {
				return err
			}
			if jsonOutput {
				return commands.GraphOutputJSON(os.Stdout, graph)
			}
			commands.GraphOutput(os.Stdout, graph)
			return nil
		},
	}
}

func newSearchCmd() *cobra.Command {
	searchCmd := &cobra.Command{
		Use:   "search",
		Short: "Search documentation using BM25 keyword matching",
	}

	searchCmd.AddCommand(
		&cobra.Command{
			Use:   "reindex",
			Short: "Rebuild the full search index from all doc files",
			RunE: func(cmd *cobra.Command, args []string) error {
				cfg, cwd, err := loadConfig()
				if err != nil {
					return err
				}
				indexPath := filepath.Join(cwd, config.DefaultConfigDir, "index")
				return commands.SearchReindex(os.Stdout, indexPath, cwd, cfg.DocsDir, cfg.Ignores)
			},
		},
		&cobra.Command{
			Use:   "keyword <query>",
			Short: "Run a BM25 keyword search against the index",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				cwd, err := os.Getwd()
				if err != nil {
					return err
				}
				indexPath := filepath.Join(cwd, config.DefaultConfigDir, "index")
				return commands.SearchKeyword(os.Stdout, indexPath, args[0])
			},
		},
	)

	return searchCmd
}

func newQuickstartCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "quickstart",
		Short: "Show a comprehensive usage guide with examples",
		Run: func(cmd *cobra.Command, args []string) {
			commands.Quickstart(os.Stdout)
		},
	}
}

func newDocsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "docs",
		Short: "Show complete command reference",
		Run: func(cmd *cobra.Command, args []string) {
			commands.Docs(os.Stdout)
		},
	}
}

func newDoctorCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check configuration health and report problems",
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			allPass, err := commands.Doctor(os.Stdout, cwd, jsonOutput)
			if err != nil {
				return err
			}
			if !allPass {
				os.Exit(1)
			}
			return nil
		},
	}
}

func newFixedCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "fixed <doc.md | folder/.autodoc>",
		Short: "Recalculate the hash for a Markdown doc, or refresh a .autodoc folder link file",
		Long: commands.FixedAcceptsLine + `, inside the repository.

  auto doc fixed docs/auth.md        write the doc's current hash (run it after reviewing the doc)
  auto doc fixed pkg/auth/.autodoc   rewrite every tag in the folder link to the current hashes

Anything else (source, data or binary files, paths outside the repository) is
refused before anything is written, with the file left untouched. Inline
[autodoc` + "(...)" + `] tags in source files are edited by hand: the refusal prints the
correct new tag for each tag in the file, with its line number.

Workflow: ` + commands.WorkflowLine + `

Exit codes: 0 = written, 1 = refused input, missing file, or a .autodoc with
unknown doc ids or malformed lines (the other tags are still refreshed). The
same with --json; a refusal prints nothing on stdout.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := args[0]
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			if !filepath.IsAbs(path) {
				path = filepath.Join(cwd, path)
			}

			cfg, _, err := loadConfig()
			if err != nil {
				return err
			}
			// Validate before anything is written: Markdown docs and
			// .autodoc files only (auto-6aon).
			kind, err := commands.CheckFixedInput(path, args[0], cwd, cfg.DocsDir, cfg.Ignores)
			if err != nil {
				return err
			}
			if kind == commands.FixedInputFolderLink {
				return runFixedFolderLink(path, args[0])
			}

			// Read old hash before fixing
			oldData, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			oldDoc := frontmatter.Parse(string(oldData))

			indexPath := filepath.Join(cwd, config.DefaultConfigDir, "index")
			if err := commands.Fixed(path, indexPath, args[0]); err != nil {
				return err
			}

			// Read new hash
			newData, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			newDoc := frontmatter.Parse(string(newData))

			if jsonOutput {
				return commands.WriteJSON(os.Stdout, commands.FixedResultJSON{
					Path:    args[0],
					OldHash: oldDoc.Hash,
					NewHash: newDoc.Hash,
				})
			}
			fmt.Printf("Updated hash for %s\n", args[0])
			return nil
		},
	}
}

func newUpdateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Check for and install the latest auto-stack release",
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := update.Run(os.Stdout, os.Stderr)
			if err != nil {
				return err
			}
			if jsonOutput {
				return commands.WriteJSON(os.Stdout, result)
			}
			fmt.Fprintln(os.Stdout, result.Message)
			return nil
		},
	}
}

// runFixedFolderLink refreshes a .autodoc folder link file's tags.
func runFixedFolderLink(absPath, displayPath string) error {
	cfg, cwd, err := loadConfig()
	if err != nil {
		return err
	}
	updates, fixErr := commands.FixedFolderLink(absPath, cwd, cfg.DocsDir, cfg.Ignores)
	if jsonOutput {
		if err := commands.WriteJSON(os.Stdout, commands.FixedFolderLinkJSON{Path: displayPath, Updated: updates}); err != nil {
			return err
		}
	} else if len(updates) == 0 {
		fmt.Printf("Folder links already current in %s\n", displayPath)
	} else {
		for _, u := range updates {
			fmt.Printf("Updated %s:%d %s -> %s\n", displayPath, u.Line, u.OldTag, u.NewTag)
		}
	}
	return fixErr
}
