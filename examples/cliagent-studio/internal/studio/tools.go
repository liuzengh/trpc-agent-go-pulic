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
	"context"
	"os"
	"time"

	"github.com/google/uuid"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine/tool"
)

// BuildThreadHostTools constructs the 3 real Host Go Tools exposed to a thread's
// CLI process over the engine's Loopback MCP gateway.
func BuildThreadHostTools(threadID, workDir string, store *Store, onUpdated func()) []engine.HostTool {
	type SaveNoteIn struct {
		Title   string `json:"title" description:"Short heading for the engineering note"`
		Content string `json:"content" description:"Markdown body of the engineering note"`
	}
	type SaveNoteOut struct {
		Saved  bool   `json:"saved"`
		NoteID string `json:"note_id"`
	}

	type ChecklistIn struct {
		Label string `json:"label" description:"Checklist item description"`
		Done  bool   `json:"done" description:"Whether the item is completed"`
	}
	type ChecklistOut struct {
		Updated bool `json:"updated"`
		Count   int  `json:"count"`
	}

	type WorkspaceInfoIn struct{}
	type WorkspaceInfoOut struct {
		WorkDir   string `json:"work_dir"`
		IsGitRepo bool   `json:"is_git_repo"`
		Branch    string `json:"branch"`
		FileCount int    `json:"file_count"`
	}

	saveNote := tool.Define("studio_save_note", "Save an engineering note to the CLI Agent Studio sidebar for this thread", func(_ context.Context, in SaveNoteIn) (SaveNoteOut, error) {
		if in.Title == "" {
			return SaveNoteOut{}, tool.Reject("title is required")
		}
		noteID := "note-" + uuid.NewString()[:8]
		_ = store.UpdateThread(threadID, func(tr *ThreadRecord) {
			tr.Notes = append(tr.Notes, StudioNote{
				ID:        noteID,
				Title:     in.Title,
				Content:   in.Content,
				CreatedAt: time.Now().UTC(),
			})
		})
		if onUpdated != nil {
			onUpdated()
		}
		return SaveNoteOut{Saved: true, NoteID: noteID}, nil
	})

	updateChecklist := tool.Define("studio_update_checklist", "Add or update a verification checklist item in CLI Agent Studio", func(_ context.Context, in ChecklistIn) (ChecklistOut, error) {
		if in.Label == "" {
			return ChecklistOut{}, tool.Reject("label is required")
		}
		var total int
		_ = store.UpdateThread(threadID, func(tr *ThreadRecord) {
			found := false
			for i := range tr.Checklist {
				if tr.Checklist[i].Label == in.Label {
					tr.Checklist[i].Done = in.Done
					tr.Checklist[i].UpdatedAt = time.Now().UTC()
					found = true
					break
				}
			}
			if !found {
				tr.Checklist = append(tr.Checklist, ChecklistItem{
					ID:        "chk-" + uuid.NewString()[:8],
					Label:     in.Label,
					Done:      in.Done,
					UpdatedAt: time.Now().UTC(),
				})
			}
			total = len(tr.Checklist)
		})
		if onUpdated != nil {
			onUpdated()
		}
		return ChecklistOut{Updated: true, Count: total}, nil
	})

	workspaceInfo := tool.Define("studio_workspace_summary", "Inspect the current thread workspace git branch and top-level file count", func(ctx context.Context, _ WorkspaceInfoIn) (WorkspaceInfoOut, error) {
		isGit, branch := IsGitRepo(ctx, workDir)
		entries, _ := os.ReadDir(workDir)
		return WorkspaceInfoOut{
			WorkDir:   workDir,
			IsGitRepo: isGit,
			Branch:    branch,
			FileCount: len(entries),
		}, nil
	})

	return []engine.HostTool{saveNote, updateChecklist, workspaceInfo}
}
