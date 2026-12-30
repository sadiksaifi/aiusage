package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"charm.land/fang/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
)

func Run(ctx context.Context) error {
	var jsonOutput, refresh, upgradeRequested bool
	cmd := &cobra.Command{
		Use:   "aiusage",
		Short: "See Claude Code and Codex usage and reset times",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if upgradeRequested {
				if cmd.Flags().NFlag() > 1 {
					return fmt.Errorf("use --upgrade on its own, without other flags")
				}
				return upgrade(cmd.Context(), cmd.OutOrStdout())
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 35*time.Second)
			defer cancel()
			terminal := term.IsTerminal(os.Stdout.Fd())
			_, noColor := os.LookupEnv("NO_COLOR")
			colors := terminal && !noColor && os.Getenv("TERM") != "dumb"
			dark := true
			var background sync.WaitGroup
			if colors && !jsonOutput {
				background.Go(func() { dark = lipgloss.HasDarkBackground(os.Stdin, os.Stdout) })
			}
			data := newClient(refresh).collect(ctx, func() login { return loadClaude(ctx) }, loadCodex, time.Now())
			// The query holds the terminal in raw mode, so it must finish before any output or exit.
			background.Wait()
			if err := data.err(); err != nil {
				return err
			}
			if jsonOutput {
				encoder := json.NewEncoder(cmd.OutOrStdout())
				encoder.SetIndent("", "  ")
				return encoder.Encode(data)
			}
			width := 120
			if terminal {
				if columns, _, err := term.GetSize(os.Stdout.Fd()); err == nil {
					width = columns
				}
			}
			output := colorprofile.NewWriter(cmd.OutOrStdout(), os.Environ())
			_, err := fmt.Fprintln(output, render(data, colors, width, dark))
			return err
		},
	}
	cmd.Flags().BoolVar(&upgradeRequested, "upgrade", false, "Upgrade via Homebrew or a SHA-256-verified release download")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print full JSON, including null fields")
	cmd.Flags().BoolVar(&refresh, "refresh", false, "Fetch current usage instead of results up to a minute old")
	return fang.Execute(ctx, cmd, fang.WithVersion(currentVersion()), fang.WithNotifySignal(os.Interrupt, syscall.SIGTERM))
}
