package adapter

import (
	"context"
	"path/filepath"
	"time"

	"github.com/lainniay/AgentBridge/internal/blackboard"
)

type Session struct {
	ID        string    `json:"id"`
	Provider  string    `json:"provider"`
	Workspace string    `json:"workspace,omitempty"`
	Title     string    `json:"title,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
	Pending   bool      `json:"pending,omitempty"`
}

type AgentAdapter interface {
	Provider() string
	ListSessions(workspace string) ([]Session, error)
	// ReadHistory returns entries in native order for the last limit turns.
	// A zero limit selects all turns.
	ReadHistory(sessionID string, limit int) ([]blackboard.Entry, error)
	Watch(ctx context.Context, sessionID string, onEntry func(blackboard.Entry) error) error
}

// LiveAdapter can recover entries written since a durable binding time. The
// caller must accept duplicate notifications when restarting a failed watcher.
type LiveAdapter interface {
	AgentAdapter
	WatchSince(ctx context.Context, sessionID string, since time.Time, onEntry func(blackboard.Entry) error) error
}

// LastTurns keeps both roles belonging to the most recent native turns.
func LastTurns(entries []blackboard.Entry, limit int) []blackboard.Entry {
	if limit <= 0 {
		return entries
	}
	turns := make(map[string]struct{})
	for i := len(entries) - 1; i >= 0 && len(turns) < limit; i-- {
		turns[entries[i].NativeTurnID] = struct{}{}
	}
	selected := make([]blackboard.Entry, 0)
	for _, entry := range entries {
		if _, ok := turns[entry.NativeTurnID]; ok {
			selected = append(selected, entry)
		}
	}
	return selected
}

func SameWorkspace(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return normalizedPath(a) == normalizedPath(b)
}

// CanonicalPath resolves path to an absolute, symlink-resolved path. When the
// leaf does not exist on disk (e.g. a deleted or not-yet-created file inside a
// symlinked workspace), the deepest existing ancestor is resolved instead.
func CanonicalPath(path string) string {
	if path == "" {
		return ""
	}
	return normalizedPath(path)
}

// PathWithinWorkspace reports whether target equals workspace or lies beneath
// it after symlink normalization on both paths.
func PathWithinWorkspace(target, workspace string) bool {
	if target == "" || workspace == "" {
		return false
	}
	rel, err := filepath.Rel(normalizedPath(workspace), normalizedPath(target))
	return err == nil && filepath.IsLocal(rel)
}

func normalizedPath(path string) string {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return resolved
	}
	cur := absolute
	var suffix []string
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return absolute
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(suffix)+1)
			parts = append(parts, resolved)
			for i := len(suffix) - 1; i >= 0; i-- {
				parts = append(parts, suffix[i])
			}
			return filepath.Join(parts...)
		}
	}
}
