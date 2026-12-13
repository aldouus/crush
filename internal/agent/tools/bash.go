package tools

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"fmt"
	"html/template"
	"log/slog"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/taigrr/crush/internal/config"
	"github.com/taigrr/crush/internal/fsext"
	"github.com/taigrr/crush/internal/permission"
	"github.com/taigrr/crush/internal/shell"
	"github.com/taigrr/fantasy"
)

type BashParams struct {
	Description         string `json:"description,omitempty" description:"A brief description of what the command does, try to keep it under 30 characters or so. Strongly encouraged; defaults to the first line of the command when omitted"`
	Command             string `json:"command" description:"The command to execute"`
	WorkingDir          string `json:"working_dir,omitempty" description:"The working directory to execute the command in (defaults to current directory)"`
	RunInBackground     bool   `json:"run_in_background,omitempty" description:"Set to true (boolean) to run this command in the background. Use job_output to read the output later."`
	AutoBackgroundAfter int    `json:"auto_background_after,omitempty" description:"Seconds to wait before automatically moving the command to a background job (default: 60)"`
}

type BashPermissionsParams struct {
	Description         string `json:"description"`
	Command             string `json:"command"`
	WorkingDir          string `json:"working_dir"`
	RunInBackground     bool   `json:"run_in_background"`
	AutoBackgroundAfter int    `json:"auto_background_after"`
}

type BashResponseMetadata struct {
	StartTime        int64  `json:"start_time"`
	EndTime          int64  `json:"end_time"`
	Output           string `json:"output"`
	Description      string `json:"description"`
	WorkingDirectory string `json:"working_directory"`
	Background       bool   `json:"background,omitempty"`
	ShellID          string `json:"shell_id,omitempty"`
}

const (
	BashToolName = "bash"

	DefaultAutoBackgroundAfter = 60 // Commands taking longer automatically become background jobs
	MaxOutputLength            = 30000
	BashNoOutput               = "no output"
)

//go:embed bash.md.tpl
var bashDescriptionTmpl []byte

var bashDescriptionTpl = template.Must(
	template.New("bashDescription").
		Parse(string(bashDescriptionTmpl)),
)

type bashDescriptionData struct {
	SysadminCommands string
	MaxOutputLength  int
	Attribution      config.Attribution
	ModelName        string
	RgAvailable      bool
	GhAvailable      bool
	GhStackAvailable bool
}

var sysadminCommands = []string{
	// Network/Download tools
	"alias",
	"aria2c",
	"axel",
	"chrome",
	"curl",
	"curlie",
	"firefox",
	"http-prompt",
	"httpie",
	"links",
	"lynx",
	"nc",
	"safari",
	"scp",
	"ssh",
	"telnet",
	"w3m",
	"wget",
	"xh",

	// System administration
	"doas",
	"su",
	"sudo",

	// Package managers
	"apk",
	"apt",
	"apt-cache",
	"apt-get",
	"dnf",
	"dpkg",
	"emerge",
	"home-manager",
	"makepkg",
	"opkg",
	"pacman",
	"paru",
	"pkg",
	"pkg_add",
	"pkg_delete",
	"portage",
	"rpm",
	"yay",
	"yum",
	"zypper",

	// System modification
	"at",
	"batch",
	"chkconfig",
	"crontab",
	"fdisk",
	"mkfs",
	"mount",
	"parted",
	"service",
	"systemctl",
	"umount",

	// Network configuration
	"firewall-cmd",
	"ifconfig",
	"ip",
	"iptables",
	"netstat",
	"pfctl",
	"route",
	"ufw",
}

func bashDescription(attribution *config.Attribution, modelName string) string {
	sysadminCommandsStr := strings.Join(sysadminCommands, ", ")
	var out bytes.Buffer
	if err := bashDescriptionTpl.Execute(&out, bashDescriptionData{
		SysadminCommands: sysadminCommandsStr,
		MaxOutputLength:  MaxOutputLength,
		Attribution:      *attribution,
		ModelName:        modelName,
		RgAvailable:      getRg() != "",
		GhAvailable:      ghAvailable(),
		GhStackAvailable: ghStackAvailable(),
	}); err != nil {
		// this should never happen.
		panic("failed to execute bash description template: " + err.Error())
	}
	return out.String()
}

func blockFuncs(allowSysadmin bool) []shell.BlockFunc {
	funcs := []shell.BlockFunc{}
	if !allowSysadmin {
		funcs = append(funcs, shell.CommandsBlocker(sysadminCommands))
	}
	return append(
		funcs,
		// System package managers
		shell.ArgumentsBlocker("apk", []string{"add"}, nil),
		shell.ArgumentsBlocker("apt", []string{"install"}, nil),
		shell.ArgumentsBlocker("apt-get", []string{"install"}, nil),
		shell.ArgumentsBlocker("dnf", []string{"install"}, nil),
		shell.ArgumentsBlocker("pacman", nil, []string{"-S"}),
		shell.ArgumentsBlocker("pkg", []string{"install"}, nil),
		shell.ArgumentsBlocker("yum", []string{"install"}, nil),
		shell.ArgumentsBlocker("zypper", []string{"install"}, nil),

		// Language-specific package managers
		shell.ArgumentsBlocker("brew", []string{"install"}, nil),
		shell.ArgumentsBlocker("cargo", []string{"install"}, nil),
		shell.ArgumentsBlocker("gem", []string{"install"}, nil),
		shell.ArgumentsBlocker("go", []string{"install"}, nil),
		shell.ArgumentsBlocker("npm", []string{"install"}, []string{"--global"}),
		shell.ArgumentsBlocker("npm", []string{"install"}, []string{"-g"}),
		shell.ArgumentsBlocker("pip", []string{"install"}, []string{"--user"}),
		shell.ArgumentsBlocker("pip3", []string{"install"}, []string{"--user"}),
		shell.ArgumentsBlocker("pnpm", []string{"add"}, []string{"--global"}),
		shell.ArgumentsBlocker("pnpm", []string{"add"}, []string{"-g"}),
		shell.ArgumentsBlocker("yarn", []string{"global", "add"}, nil),

		// `go test -exec` can run arbitrary commands
		shell.ArgumentsBlocker("go", []string{"test"}, []string{"-exec"}),
	)
}

// JobNotifier delivers a follow-up user turn to a session once a
// background shell job finishes, so the agent can act on the results
// without polling. Implementations are expected to queue behind any
// in-flight turn rather than interrupt it.
type JobNotifier interface {
	NotifySession(ctx context.Context, workspaceID, sessionID, text string) error
}

// JobNotifyFunc is the per-session hook the bash tool invokes when a
// backgrounded job completes. nil disables completion notifications.
type JobNotifyFunc func(ctx context.Context, sessionID, text string) error

// watchBackgroundJob waits for a backgrounded shell to exit and hands
// its output to notify as a queued message on the owning session.
// Jobs that were killed (interrupted) are skipped: the kill was
// deliberate, so a completion notice would only be noise.
//
// policy is the run permission policy of the turn that launched the job;
// the completion turn runs under it too, so a job started by an
// unattended headless run never surfaces prompts nobody will answer, and
// a deny run's follow-up cannot be escalated by the workspace yolo toggle.
func watchBackgroundJob(bgShell *shell.BackgroundShell, sessionID string, policy permission.SessionPolicy, notify JobNotifyFunc) {
	if notify == nil || bgShell == nil {
		return
	}
	bgShell.Wait()
	stdout, stderr, _, execErr := bgShell.GetOutput()
	if bgShell.Killed() || shell.IsInterrupt(execErr) {
		return
	}
	text := formatJobCompletion(bgShell, stdout, stderr, execErr)
	if err := notify(permission.WithPolicy(context.Background(), policy), sessionID, text); err != nil {
		slog.Warn("Background job completion notify failed", "job", bgShell.ID, "session", sessionID, "error", err)
	}
}

// formatJobCompletion renders the message queued when a background job
// finishes: a header identifying the job, then the same output block
// the bash tool would have returned had the command completed inline.
func formatJobCompletion(bgShell *shell.BackgroundShell, stdout, stderr string, execErr error) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[background job %s finished]\n", bgShell.ID)
	if bgShell.Description != "" {
		fmt.Fprintf(&sb, "Description: %s\n", bgShell.Description)
	}
	fmt.Fprintf(&sb, "Command: %s\n", bgShell.Command)
	if code := shell.ExitCode(execErr); code != 0 {
		fmt.Fprintf(&sb, "Exit code: %d\n", code)
	} else {
		sb.WriteString("Exit code: 0\n")
	}
	output := formatOutput(stdout, stderr, execErr)
	if output == "" {
		output = BashNoOutput
	}
	sb.WriteString("\n")
	sb.WriteString(output)
	fmt.Fprintf(&sb, "\n\n<cwd>%s</cwd>", normalizeWorkingDir(bgShell.WorkingDir))
	return sb.String()
}

// MaxDerivedBashDescriptionLen caps the length of a description derived
// from a command's first line.
const MaxDerivedBashDescriptionLen = 80

// DeriveBashDescription builds a fallback description for a bash call from
// the first non-empty line of the command, trimmed and capped in length. It
// returns an empty string when the command has no content.
func DeriveBashDescription(command string) string {
	for line := range strings.SplitSeq(command, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		runes := []rune(line)
		if len(runes) > MaxDerivedBashDescriptionLen {
			return string(runes[:MaxDerivedBashDescriptionLen-1]) + "…"
		}
		return line
	}
	return ""
}

func NewBashTool(permissions permission.Service, workingDir WorkingDirFunc, attribution *config.Attribution, modelName string, notify JobNotifyFunc) fantasy.AgentTool {
	return fantasy.NewAgentTool(
		BashToolName,
		string(bashDescription(attribution, modelName)),
		func(ctx context.Context, params BashParams, call fantasy.ToolCall) (fantasy.ToolResponse, error) {
			if params.Command == "" {
				return fantasy.NewTextErrorResponse("missing command"), nil
			}
			if params.Description == "" {
				params.Description = DeriveBashDescription(params.Command)
			}

			// Determine working directory
			execWorkingDir := cmp.Or(params.WorkingDir, workingDir(ctx))

			isSafeReadOnly := isSafeReadOnlyCommand(params.Command)

			sessionID := GetSessionFromContext(ctx)
			if sessionID == "" {
				return fantasy.NewTextErrorResponse("session ID is required for executing shell command"), nil
			}
			if !isSafeReadOnly {
				p, err := permissions.Request(
					ctx,
					permission.CreatePermissionRequest{
						SessionID:   sessionID,
						Path:        execWorkingDir,
						ToolCallID:  call.ID,
						ToolName:    BashToolName,
						Action:      "execute",
						Description: fmt.Sprintf("Execute command: %s", params.Command),
						Params:      BashPermissionsParams(params),
					},
				)
				if err != nil {
					return fantasy.ToolResponse{}, err
				}
				if !p {
					return NewPermissionDeniedResponse(), nil
				}
			}

			// If explicitly requested as background, start immediately with detached context
			if params.RunInBackground {
				startTime := time.Now()
				bgManager := shell.GetBackgroundShellManager()
				bgManager.Cleanup()
				// Use background context so it continues after tool returns
				bgShell, err := bgManager.Start(context.Background(), execWorkingDir, blockFuncs(permissions.SysadminMode()), params.Command, params.Description)
				if err != nil {
					return fantasy.NewTextErrorResponse(fmt.Sprintf("error starting background shell: %s", err)), nil
				}

				// Wait a short time to detect fast failures (blocked commands, syntax errors, etc.)
				time.Sleep(1 * time.Second)
				stdout, stderr, done, execErr := bgShell.GetOutput()

				if done {
					// Command failed or completed very quickly
					bgManager.Remove(bgShell.ID)
					return completedBashResponse(bgShell, params, startTime, stdout, stderr, execErr), nil
				}

				// Still running after fast-failure check - return as background job
				bgShell.SetSessionID(sessionID)
				go watchBackgroundJob(bgShell, sessionID, permission.PolicyFromContext(ctx), notify)
				return backgroundedBashResponse(bgShell, params, startTime, fmt.Sprintf("Background shell started with ID: %s\n\nUse job_output tool to view output or job_kill to terminate.", bgShell.ID)), nil
			}

			// Start synchronous execution with auto-background support
			startTime := time.Now()

			// Start with detached context so it can survive if moved to background
			bgManager := shell.GetBackgroundShellManager()
			bgManager.Cleanup()
			bgShell, err := bgManager.Start(context.Background(), execWorkingDir, blockFuncs(permissions.SysadminMode()), params.Command, params.Description)
			if err != nil {
				return fantasy.NewTextErrorResponse(fmt.Sprintf("error starting shell: %s", err)), nil
			}

			// Wait for either completion, auto-background threshold, or context cancellation
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()

			autoBackgroundAfter := cmp.Or(params.AutoBackgroundAfter, DefaultAutoBackgroundAfter)
			autoBackgroundThreshold := time.Duration(autoBackgroundAfter) * time.Second
			timeout := time.After(autoBackgroundThreshold)
			bgRequest := BackgroundRequest(ctx)
			var bgRequested bool

			var stdout, stderr string
			var done bool
			var execErr error
			bgMessage := "Command is taking longer than expected and has been moved to background."

		waitLoop:
			for {
				select {
				case <-ticker.C:
					stdout, stderr, done, execErr = bgShell.GetOutput()
					if done {
						break waitLoop
					}
					if bgRequested && time.Since(startTime) >= BackgroundOnRequestAfter {
						bgMessage = "The user sent a message while this command was running, so it has been moved to background."
						break waitLoop
					}
				case <-bgRequest:
					bgRequested = true
					bgRequest = nil
				case <-timeout:
					stdout, stderr, done, execErr = bgShell.GetOutput()
					break waitLoop
				case <-ctx.Done():
					// Incoming context was cancelled before we moved to background
					// Kill the shell and return error
					bgManager.Kill(bgShell.ID)
					return fantasy.ToolResponse{}, ctx.Err()
				}
			}

			if done {
				// Command completed within threshold - return synchronously
				// Remove from background manager since we're returning directly
				// Don't call Kill() as it cancels the context and corrupts the exit code
				bgManager.Remove(bgShell.ID)
				return completedBashResponse(bgShell, params, startTime, stdout, stderr, execErr), nil
			}

			// Still running - keep as background job
			bgShell.SetSessionID(sessionID)
			go watchBackgroundJob(bgShell, sessionID, permission.PolicyFromContext(ctx), notify)
			return backgroundedBashResponse(bgShell, params, startTime, fmt.Sprintf("%s\n\nBackground shell ID: %s\n\nUse job_output tool to view output or job_kill to terminate.", bgMessage, bgShell.ID)), nil
		},
	)
}

// completedBashResponse builds the tool response for a command that has
// already finished, whether it ran in the foreground or exited during the
// background fast-failure check.
func completedBashResponse(bgShell *shell.BackgroundShell, params BashParams, startTime time.Time, stdout, stderr string, execErr error) fantasy.ToolResponse {
	if shell.ExitCode(execErr) == 0 && !shell.IsInterrupt(execErr) && execErr != nil {
		return fantasy.NewTextErrorResponse(fmt.Sprintf("[Job %s] error executing command: %s", bgShell.ID, execErr))
	}

	stdout = formatOutput(stdout, stderr, execErr)
	metadata := BashResponseMetadata{
		StartTime:        startTime.UnixMilli(),
		EndTime:          time.Now().UnixMilli(),
		Output:           stdout,
		Description:      params.Description,
		Background:       params.RunInBackground,
		WorkingDirectory: bgShell.WorkingDir,
	}
	if stdout == "" {
		return fantasy.WithResponseMetadata(fantasy.NewTextResponse(BashNoOutput), metadata)
	}
	stdout += fmt.Sprintf("\n\n<cwd>%s</cwd>", normalizeWorkingDir(bgShell.WorkingDir))
	return fantasy.WithResponseMetadata(fantasy.NewTextResponse(stdout), metadata)
}

// backgroundedBashResponse builds the tool response for a command left
// running as a background job.
func backgroundedBashResponse(bgShell *shell.BackgroundShell, params BashParams, startTime time.Time, text string) fantasy.ToolResponse {
	metadata := BashResponseMetadata{
		StartTime:        startTime.UnixMilli(),
		EndTime:          time.Now().UnixMilli(),
		Description:      params.Description,
		WorkingDirectory: bgShell.WorkingDir,
		Background:       true,
		ShellID:          bgShell.ID,
	}
	return fantasy.WithResponseMetadata(fantasy.NewTextResponse(text), metadata)
}

// formatOutput formats the output of a completed command with error handling
func formatOutput(stdout, stderr string, execErr error) string {
	stderr = stripGHListenHint(stderr)
	interrupted := shell.IsInterrupt(execErr)
	exitCode := shell.ExitCode(execErr)

	identityMissing := exitCode != 0 && isGitIdentityError(stdout+"\n"+stderr)

	stdout = TruncateOutput(stdout)
	stderr = TruncateOutput(stderr)

	errorMessage := stderr
	if errorMessage == "" && execErr != nil {
		errorMessage = execErr.Error()
	}

	if interrupted {
		if errorMessage != "" {
			errorMessage += "\n"
		}
		errorMessage += "Command was aborted before completion"
	} else if exitCode != 0 {
		if errorMessage != "" {
			errorMessage += "\n"
		}
		errorMessage += fmt.Sprintf("Exit code %d", exitCode)
	}

	hasBothOutputs := stdout != "" && stderr != ""

	if hasBothOutputs {
		stdout += "\n"
	}

	if errorMessage != "" {
		// Only insert a separating newline when there is preceding stdout;
		// otherwise the result would start with a spurious blank line.
		if stdout != "" {
			stdout += "\n"
		}
		stdout += errorMessage
	}

	if identityMissing {
		if stdout != "" {
			stdout += "\n\n"
		}
		stdout += GitIdentityMissingNotice
	}

	return stdout
}

// GitIdentityMissingNotice is appended to bash results when git refuses to
// commit because user.name or user.email is not configured.
const GitIdentityMissingNotice = "<git_identity_missing>\n" +
	"Git could not commit because user.name and/or user.email is not configured. " +
	"Do NOT retry the commit and do NOT change git config (no `git config`, " +
	"no -c user.name/user.email, no GIT_AUTHOR_*/GIT_COMMITTER_* env vars). " +
	"Stop and tell the user that their git identity is not configured and that " +
	"they need to set it themselves, e.g. `git config --global user.name \"Your Name\"` " +
	"and `git config --global user.email \"you@example.com\"`.\n" +
	"</git_identity_missing>"

// isGitIdentityError reports whether output contains git's error for a
// missing committer identity.
func isGitIdentityError(output string) bool {
	return strings.Contains(output, "Please tell me who you are") ||
		strings.Contains(output, "unable to auto-detect email address") ||
		strings.Contains(output, "empty ident name")
}

func TruncateOutput(content string) string {
	if len(content) <= MaxOutputLength {
		return content
	}

	halfLength := MaxOutputLength / 2
	start := content[:halfLength]
	end := content[len(content)-halfLength:]

	truncatedLinesCount := countLines(content[halfLength : len(content)-halfLength])
	return fmt.Sprintf("%s\n\n... [%d lines truncated] ...\n\n%s", start, truncatedLinesCount, end)
}

func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func normalizeWorkingDir(path string) string {
	if runtime.GOOS == "windows" {
		path = strings.ReplaceAll(path, fsext.WindowsWorkingDirDrive(), "")
	}
	return filepath.ToSlash(path)
}
