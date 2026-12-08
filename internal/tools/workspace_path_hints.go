package tools

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/helpin-ai/agent-runtime/internal/agentcore"
)

// Display one usable selector per checkout. Clone URLs and filesystem roots
// are connection details, so never use them as suggested selectors.
func repositorySelectorHint(lease *agentcore.WorkspaceLease) string {
	names := make(map[string]bool)
	add := func(values ...string) {
		for _, name := range values {
			if name == "" || filepath.IsAbs(name) || strings.ContainsAny(name, ":\\\r\n") {
				continue
			}
			names[name] = true
			return
		}
	}
	meta := lease.Metadata
	add(stringFromAnyMap(meta, "repo_alias"), stringFromAnyMap(meta, "repo_full_name"), stringFromAnyMap(meta, "repository_id"))
	for key, raw := range repositoryWorkspaceEntries(lease) {
		entry, _ := raw.(map[string]interface{})
		if stringFromAnyMap(entry, "root_path") == "" {
			continue
		}
		add(stringFromAnyMap(entry, "alias"), key, stringFromAnyMap(entry, "repo_full_name"), stringFromAnyMap(entry, "repository_id"))
	}
	if len(names) == 0 {
		return "Omit repository to use the primary checkout."
	}
	aliases := make([]string, 0, len(names))
	for name := range names {
		aliases = append(aliases, fmt.Sprintf("%q", name))
	}
	sort.Strings(aliases)
	return "Checked-out repositories: " + strings.Join(aliases, ", ") + ". Omit repository to use the primary checkout."
}

func existingRepositoryPath(root, path string, directoriesOnly bool) (string, error) {
	abs, err := safeWorkspacePath(root, path)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(abs); err == nil {
		return abs, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	missing := filepath.Clean(path)
	message := "path does not exist in this checkout: " + displayReadPath(missing, maxReadDisplayedPathRunes)
	checkout, err := os.OpenRoot(root)
	if err != nil {
		return "", fmt.Errorf("%s", message)
	}
	defer checkout.Close()
	for child := missing; child != "."; child = filepath.Dir(child) {
		parent := filepath.Dir(child)
		dir, err := checkout.OpenRoot(parent)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			break
		}
		message += ". Nearest existing directory: " + displayReadPath(filepath.ToSlash(parent), maxReadDisplayedPathRunes)
		names := nearbyWorkspaceEntries(dir, parent, filepath.Base(child), directoriesOnly || child != missing)
		dir.Close()
		if len(names) > 0 {
			message += ". Nearby paths: " + strings.Join(names, ", ")
		}
		break
	}
	return "", fmt.Errorf("%s", message)
}

func nearbyWorkspaceEntries(root *os.Root, parent, missing string, directoriesOnly bool) []string {
	dir, err := root.Open(".")
	if err != nil {
		return nil
	}
	defer dir.Close()
	entries, err := dir.ReadDir(256)
	if err != nil && err != io.EOF {
		return nil
	}
	type candidate struct {
		name   string
		prefix int
	}
	var candidates []candidate
	target := []rune(strings.ToLower(missing))
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&os.ModeSymlink != 0 || excludedWorkspaceDirs[name] || (directoriesOnly && !entry.IsDir()) {
			continue
		}
		prefix := 0
		for _, r := range strings.ToLower(name) {
			if prefix >= len(target) || r != target[prefix] {
				break
			}
			prefix++
		}
		candidates = append(candidates, candidate{name, prefix})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].prefix == candidates[j].prefix {
			return candidates[i].name < candidates[j].name
		}
		return candidates[i].prefix > candidates[j].prefix
	})
	var names []string
	for _, c := range candidates[:min(len(candidates), 3)] {
		names = append(names, displayReadPath(filepath.ToSlash(filepath.Join(parent, c.name)), maxReadDisplayedPathRunes))
	}
	return names
}
