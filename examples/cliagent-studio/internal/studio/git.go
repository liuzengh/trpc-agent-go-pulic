//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package studio

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// GitStatusSummary represents the Git state of a workspace or worktree.
type GitStatusSummary struct {
	IsGitRepo bool          `json:"is_git_repo"`
	Branch    string        `json:"branch,omitempty"`
	WorkDir   string        `json:"work_dir"`
	Files     []GitFileDiff `json:"files"`
	RawDiff   string        `json:"raw_diff,omitempty"`
}

// GitFileDiff describes one modified or untracked file in the workspace.
type GitFileDiff struct {
	Path   string `json:"path"`
	Status string `json:"status"` // "M", "A", "D", "??"
	Diff   string `json:"diff"`
}

// IsGitRepo checks whether dir is inside a Git working tree.
func IsGitRepo(ctx context.Context, dir string) (bool, string) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return false, ""
	}
	return true, strings.TrimSpace(string(out))
}

// CreateWorktree creates an isolated git worktree + branch for a thread,
// implementing Architecture Redline #3 (orchestrator/host owns worktree isolation;
// engine only receives WorkDir).
func CreateWorktree(ctx context.Context, repoDir, worktreeBaseDir, threadID string) (wtPath, branchName string, err error) {
	ok, _ := IsGitRepo(ctx, repoDir)
	if !ok {
		return "", "", fmt.Errorf("%q is not a git repository", repoDir)
	}
	if err := os.MkdirAll(worktreeBaseDir, 0o755); err != nil {
		return "", "", err
	}
	short := threadID
	if len(short) > 12 {
		short = short[:12]
	}
	branchName = "studio/" + short
	wtPath = filepath.Join(worktreeBaseDir, short)

	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "worktree", "add", "-b", branchName, wtPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("git worktree add failed: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	return wtPath, branchName, nil
}

// InspectGitDiff gathers live git status and unified diffs for workDir.
func InspectGitDiff(ctx context.Context, workDir string) GitStatusSummary {
	summary := GitStatusSummary{
		WorkDir: workDir,
		Files:   []GitFileDiff{},
	}
	ok, branch := IsGitRepo(ctx, workDir)
	if !ok {
		return summary
	}
	summary.IsGitRepo = true
	summary.Branch = branch

	stCmd := exec.CommandContext(ctx, "git", "-C", workDir, "status", "--porcelain")
	stOut, err := stCmd.Output()
	if err != nil {
		return summary
	}

	var combined bytes.Buffer
	for _, line := range strings.Split(strings.TrimRight(string(stOut), "\n"), "\n") {
		if len(line) < 4 {
			continue
		}
		code := strings.TrimSpace(line[:2])
		relPath := strings.TrimSpace(line[3:])
		if relPath == "" {
			continue
		}

		var fileDiff string
		if code == "??" {
			data, err := os.ReadFile(filepath.Join(workDir, relPath))
			if err == nil {
				var b strings.Builder
				fmt.Fprintf(&b, "--- /dev/null\n+++ b/%s\n@@ -0,0 +1,%d @@\n", relPath, strings.Count(string(data), "\n")+1)
				for _, l := range strings.Split(string(data), "\n") {
					b.WriteString("+" + l + "\n")
				}
				fileDiff = b.String()
			}
		} else {
			dCmd := exec.CommandContext(ctx, "git", "-C", workDir, "diff", "HEAD", "--", relPath)
			if out, err := dCmd.Output(); err == nil {
				fileDiff = string(out)
			}
		}

		summary.Files = append(summary.Files, GitFileDiff{
			Path:   relPath,
			Status: code,
			Diff:   fileDiff,
		})
		combined.WriteString(fileDiff)
	}
	summary.RawDiff = combined.String()
	return summary
}
