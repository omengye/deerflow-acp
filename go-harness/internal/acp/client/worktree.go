package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/omengye/deerflow-acp/go-harness/internal/session"
)

const gitTaskTrees = "acp-git-worktrees"

// A Git checkout can contain user work beyond the lifetime of its chat.
// Keep it outside the two disposable session-state directories.
type gitBinding struct {
	CommonDir string `json:"common_dir"`
	Base      string `json:"base"`
	Source    string `json:"source"`
	RepoLocal bool   `json:"repo_local,omitempty"`
}

func (b TaskBinding) gitWorkspace(ctx context.Context, root, cwd, agent string, resume bool) (string, error) {
	source, err := gitDirectory(ctx, cwd, "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("create ACP worktree: %q must belong to a Git repository: %w", cwd, err)
	}
	rel, err := filepath.Rel(source, normalizeGitPath(cwd))
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("ACP working directory %q is outside Git root %q", cwd, source)
	}
	common, err := gitDirectory(ctx, source, "--git-common-dir")
	if err != nil {
		return "", err
	}
	key := identityDigest(b.TaskID + "\x00" + agent)[:32]
	base := filepath.Join(root, gitTaskTrees, identityDigest(b.ParentSessionID)[:32], key)
	// Store the binding before starting git. A crash after worktree add can
	// then reattach the same checkout without resetting edits or creating one
	// from a different commit.
	if !resume {
		if err := os.MkdirAll(base, 0700); err != nil {
			return "", err
		}
	}
	if err := ownedDirectory(root, base); err != nil {
		return "", err
	}
	record, err := readGitBinding(base)
	if errors.Is(err, os.ErrNotExist) && !resume {
		record = gitBinding{CommonDir: common, Source: source}
		_, normal := gitCheckoutPath(root, base, record)
		if runtime.GOOS == "windows" && len(normal) > 209 {
			record.RepoLocal = true
			_, local := gitCheckoutPath(root, base, record)
			record.RepoLocal = len(local) < len(normal)
		}
		_, checkout := gitCheckoutPath(root, base, record)
		if _, statErr := os.Lstat(checkout); !errors.Is(statErr, os.ErrNotExist) {
			return "", errors.New("ACP worktree already exists without a saved binding")
		}
		head, err := runGit(ctx, source, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil {
			return "", fmt.Errorf("ACP worktree requires a committed Git revision: %w", err)
		}
		record.Base = head
		data, err := json.Marshal(record)
		if err != nil {
			return "", err
		}
		if err := writeSessionState(filepath.Join(base, "binding.json"), data); err != nil {
			return "", err
		}
	} else if err != nil {
		return "", err
	}
	if !session.SameWorkspace(record.CommonDir, common) || !session.SameWorkspace(record.Source, source) {
		return "", errors.New("ACP task belongs to another Git workspace")
	}
	anchor, checkout := gitCheckoutPath(root, base, record)
	if !record.RepoLocal {
		if !resume {
			if err := os.MkdirAll(filepath.Dir(checkout), 0700); err != nil {
				return "", err
			}
		}
		if err := ownedDirectory(root, filepath.Dir(checkout)); err != nil {
			return "", err
		}
	}
	if _, err := os.Lstat(checkout); errors.Is(err, os.ErrNotExist) {
		if resume {
			return "", fmt.Errorf("saved ACP worktree %q no longer exists", checkout)
		}
		checkoutArg := processDirectory(filepath.Dir(checkout))
		checkoutArg = filepath.Join(checkoutArg, filepath.Base(checkout))
		// Git's internal checkout helper exports <argument>/.git as GIT_DIR.
		// Use the filesystem's absolute alias when available; a relative path
		// may resolve differently when the helper switches into the checkout.
		if _, err := runGit(ctx, source, "worktree", "add", "--detach", "--", checkoutArg, record.Base); err != nil {
			return "", fmt.Errorf("create ACP worktree at %q: %w", checkout, err)
		}
	} else if err != nil {
		return "", err
	}
	if err := verifyCheckout(ctx, anchor, checkout, common); err != nil {
		return "", err
	}
	target := filepath.Join(checkout, rel)
	canonical, err := session.NormalizeWorkspace(target)
	if err != nil || !session.SameWorkspace(canonical, target) {
		return "", fmt.Errorf("selected directory %q is absent or redirected in the ACP worktree", rel)
	}
	return canonical, nil
}

// Keep long per-parent and per-task hashes in the binding store only. A flat
// 128-bit checkout ID covers both, and leaves space for project subdirectories
// on Windows. When available a filesystem alias can further shorten argv/cwd.
func gitCheckoutPath(root, base string, record gitBinding) (anchor, checkout string) {
	id := filepath.Base(filepath.Dir(base)) + "/" + filepath.Base(base)
	if record.RepoLocal {
		// Git for Windows expands short names internally. If the isolated host
		// directory exceeds Git's own cwd/GIT_DIR bounds, keep only this checkout
		// inside the repository's administrative area. Include its owning host.
		sum := sha256.Sum256([]byte(workspaceDigest(root) + "/" + id))
		key := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:16])
		return record.CommonDir, filepath.Join(record.CommonDir, "dfw-"+strings.ToLower(key))
	}
	return root, filepath.Join(root, "acp-wt", identityDigest(id)[:32])
}

func readGitBinding(base string) (gitBinding, error) {
	var record gitBinding
	data, err := readSessionState(filepath.Join(base, "binding.json"))
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, err
	}
	if !filepath.IsAbs(record.CommonDir) || !filepath.IsAbs(record.Source) || !validObjectID(record.Base) {
		return record, errors.New("invalid ACP Git worktree binding")
	}
	return record, nil
}

func validObjectID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}

func ownedDirectory(root, directory string) error {
	canonicalRoot, err := session.NormalizeWorkspace(root)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, directory)
	if err != nil || !filepath.IsLocal(relative) || relative == "." {
		return errors.New("ACP Git worktree path escapes the host state directory")
	}
	actual, err := session.NormalizeWorkspace(directory)
	if err != nil || !session.SameWorkspace(actual, filepath.Join(canonicalRoot, relative)) {
		return fmt.Errorf("ACP Git worktree directory %q is missing or redirected", directory)
	}
	return nil
}

func verifyCheckout(ctx context.Context, root, checkout, common string) error {
	if err := ownedDirectory(root, checkout); err != nil {
		return err
	}
	top, err := gitDirectory(ctx, checkout, "--show-toplevel")
	if err != nil {
		return fmt.Errorf("resolve ACP Git worktree: %w", err)
	}
	if !session.SameWorkspace(top, normalizeGitPath(checkout)) {
		return fmt.Errorf("saved ACP worktree %q resolves to another Git checkout %q", checkout, top)
	}
	actualCommon, err := gitDirectory(ctx, checkout, "--git-common-dir")
	if err != nil || !session.SameWorkspace(common, actualCommon) {
		return errors.New("saved ACP worktree belongs to another repository")
	}
	gitDir, err := gitDirectory(ctx, checkout, "--git-dir")
	if err != nil || !session.SameWorkspace(filepath.Dir(gitDir), filepath.Join(common, "worktrees")) {
		return errors.New("saved ACP worktree is not a linked checkout")
	}
	backlink, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return err
	}
	path := strings.TrimSuffix(strings.TrimSuffix(string(backlink), "\n"), "\r")
	if !filepath.IsAbs(path) { // Git worktree.useRelativePaths
		path = filepath.Join(gitDir, path)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil || !session.SameWorkspace(normalizeGitPath(path), normalizeGitPath(filepath.Join(checkout, ".git"))) {
		return errors.New("saved ACP worktree registration points to another checkout")
	}
	return nil
}

func gitDirectory(ctx context.Context, cwd, option string) (string, error) {
	path, err := runGit(ctx, cwd, "rev-parse", "--path-format=absolute", option)
	if err != nil {
		return "", err
	}
	return session.NormalizeWorkspace(normalizeGitPath(filepath.FromSlash(path)))
}

// Cap output, including errors from custom Git filters. A truncated status
// must never be mistaken for a clean checkout.
type gitOutput struct {
	buf bytes.Buffer
}

func (out *gitOutput) Write(p []byte) (int, error) {
	if out.buf.Len()+len(p) > 16*1024 {
		return 0, errors.New("Git output exceeded 16 KiB")
	}
	return out.buf.Write(p)
}

func runGit(ctx context.Context, cwd string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	shortDir := processDirectory(cwd)
	command := exec.CommandContext(ctx, "git", append([]string{"-C", shortDir, "-c", "core.hooksPath=" + os.DevNull, "-c", "core.longpaths=true"}, args...)...)
	hideGitWindow(command)
	command.Dir = shortDir
	command.Env = childEnvironment(nil)
	command.WaitDelay = 2 * time.Second
	var output, diagnostic gitOutput
	command.Stdout = &output
	command.Stderr = &diagnostic
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(diagnostic.buf.String()))
	}
	return strings.TrimSuffix(strings.TrimSuffix(output.buf.String(), "\n"), "\r"), nil
}

// Only release a registered checkout still at its original revision and
// wholly clean (including ignored files). Preserve edits, commits and unknown
// registrations on the host for recovery, even after the parent is deleted.
func cleanupGitTrees(ctx context.Context, root, parentDir string) error {
	if _, err := os.Lstat(parentDir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := ownedDirectory(root, parentDir); err != nil {
		return err
	}
	tasks, err := os.ReadDir(parentDir)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !task.IsDir() || len(task.Name()) != 32 || strings.Trim(task.Name(), "0123456789abcdef") != "" {
			continue
		}
		base := filepath.Join(parentDir, task.Name())
		if err := ownedDirectory(root, base); err != nil {
			continue
		}
		record, err := readGitBinding(base)
		if err != nil {
			continue
		}
		anchor, checkout := gitCheckoutPath(root, base, record)
		if err := verifyCheckout(ctx, anchor, checkout, record.CommonDir); err != nil {
			continue
		}
		head, err := runGit(ctx, checkout, "rev-parse", "--verify", "HEAD^{commit}")
		if err != nil || head != record.Base {
			continue
		}
		changes, err := runGit(ctx, checkout, "status", "--porcelain", "--ignored", "--untracked-files=all", "--ignore-submodules=none")
		if err != nil || changes != "" {
			continue
		}
		// Git rechecks for edits and locked worktrees before unregistering.
		if _, err := runGit(ctx, record.Source, "worktree", "remove", "--", processDirectory(checkout)); err != nil {
			continue
		}
		if err := os.Remove(filepath.Join(base, "binding.json")); err != nil {
			return err
		}
		// Never recursively delete unexpected user files.
		_ = os.Remove(base)
	}
	_ = os.Remove(parentDir) // retained worktrees keep the directory nonempty
	return nil
}
