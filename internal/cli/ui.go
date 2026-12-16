package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/JacobZyy/jtao/internal/scheduler"
	"github.com/JacobZyy/jtao/internal/ui"
	"github.com/JacobZyy/jtao/internal/workflow"
)

func newUICmd(app *App) *cobra.Command {
	var addr string
	var scanDirs []string
	var scanDepth int
	var noOpen bool

	cmd := &cobra.Command{
		Use:   "ui",
		Short: "Start the read-only local web progress board for all WorkItems across repositories",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if workflow.HasWorkflowDB(app.Workspace) {
				_ = workflow.RegisterWorkspace(app.Workspace)
			}

			for _, rawDir := range scanDirs {
				dir := expandHomePrefix(rawDir)
				found, err := workflow.ScanWorkspaces(dir, scanDepth)
				if err != nil {
					return fmt.Errorf("scan %s: %w", rawDir, err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "scanned %s: discovered %d workspace(s)\n", dir, len(found))
			}

			registered, err := workflow.ListRegisteredWorkspaces()
			if err != nil {
				return err
			}

			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return fmt.Errorf("listen on %s: %w", addr, err)
			}

			uiServer := &ui.Server{
				Workflow: app.Workflow,
			}
			httpServer := &http.Server{
				Handler:           uiServer.Handler(),
				ReadHeaderTimeout: 10 * time.Second,
			}

			url := "http://" + ln.Addr().String()
			fmt.Fprintf(cmd.OutOrStdout(), "jtao ui listening on %s (%d registered workspace(s))\n", url, len(registered))
			if len(registered) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "tip: run `jtao ui --scan <your-code-dir>` once to discover existing repositories")
			}

			if !noOpen {
				openBrowserBestEffort(url)
			}

			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			// Shutdown alone waits for active SSE streams without canceling them.
			httpServer.BaseContext = func(net.Listener) context.Context { return ctx }
			sweepDone := make(chan struct{})
			defer func() { stop(); <-sweepDone }()
			go func() {
				defer close(sweepDone)
				for _, root := range registered {
					if ctx.Err() != nil {
						return
					}
					if _, err := scheduler.SweepTerminalWorktrees(ctx, app.Workflow, root, false); err != nil && ctx.Err() == nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "worktree cleanup %s: %v\n", root, err)
					}
				}
			}()

			errCh := make(chan error, 1)
			go func() {
				if serveErr := httpServer.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
					errCh <- serveErr
					return
				}
				errCh <- nil
			}()

			select {
			case <-ctx.Done():
				shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				httpCtx, cancelHTTP := context.WithTimeout(shutdownCtx, 3*time.Second)
				defer cancelHTTP()
				httpDone := make(chan struct{})
				go func() {
					defer close(httpDone)
					_ = httpServer.Shutdown(httpCtx)
				}()
				if err := uiServer.Deploy.Jobs.Shutdown(shutdownCtx); err != nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "deploy shutdown: %v\n", err)
				}
				<-httpDone
				return <-errCh
			case serveErr := <-errCh:
				return serveErr
			}
		},
	}

	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:17330", "Local listen address")
	cmd.Flags().StringSliceVar(&scanDirs, "scan", nil, "Directory to scan for existing .jtao/workflow/workflow.db repositories")
	cmd.Flags().IntVar(&scanDepth, "scan-depth", 4, "Maximum directory depth for --scan")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "Do not automatically open the browser")
	return cmd
}

func expandHomePrefix(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return filepath.Join(home, trimmed[2:])
		}
	}
	return trimmed
}

func openBrowserBestEffort(url string) {
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		c = exec.Command("open", url)
	case "linux":
		c = exec.Command("xdg-open", url)
	case "windows":
		c = exec.Command("cmd", "/c", "start", url)
	default:
		return
	}
	_ = c.Start()
}
