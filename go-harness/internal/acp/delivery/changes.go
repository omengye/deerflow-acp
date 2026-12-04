package delivery

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const (
	maxSample   = 128 << 10
	maxSnapshot = 8 << 20
	maxPaths    = 4096
)

type fileSample struct {
	data                []byte
	size                int64
	exists, unavailable bool
}

type worktreeSnapshot struct {
	git     bool
	head    string
	files   map[string]fileSample
	partial bool
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		return 0, errors.New("git evidence output exceeded limit")
	}
	return b.buf.Write(p)
}

func git(ctx context.Context, cwd string, limit int, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false"}, args...)...)
	cmd.Dir = cwd
	hideProcess(cmd)
	cmd.WaitDelay = time.Second
	out := &limitedBuffer{limit: limit}
	cmd.Stdout = out
	err := cmd.Run()
	return out.buf.Bytes(), err
}

// openRoot prevents a concurrently changed workspace entry from resolving
// outside the directory the task was assigned.
func sample(root *os.Root, name string) fileSample {
	info, err := root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return fileSample{}
	}
	if err != nil {
		return fileSample{unavailable: true}
	}
	s := fileSample{exists: true, size: info.Size()}
	if !info.Mode().IsRegular() || info.Size() > maxSample {
		s.unavailable = true
		return s
	}
	f, err := root.Open(name)
	if err != nil {
		s.unavailable = true
		return s
	}
	defer f.Close()
	s.data, err = io.ReadAll(io.LimitReader(f, maxSample+1))
	if err != nil || len(s.data) > maxSample {
		s.unavailable = true
		s.data = nil
	}
	return s
}

func fileNames(ctx context.Context, cwd string, gitRepo bool, head string) ([]string, bool) {
	names := make(map[string]bool)
	partial := false
	if gitRepo {
		commands := [][]string{{"ls-files", "--others", "--exclude-standard", "-z", "--", "."}}
		if head != "" {
			commands = append(commands, []string{"diff", "--no-ext-diff", "--no-textconv", "--relative", "--no-renames", "--name-only", "-z", head, "--", "."})
		} else {
			commands = append(commands, []string{"ls-files", "--cached", "-z", "--", "."})
		}
		for _, args := range commands {
			raw, err := git(ctx, cwd, 2<<20, args...)
			if err != nil {
				partial = true
				continue
			}
			for _, name := range strings.Split(string(raw), "\x00") {
				if name == "" {
					continue
				}
				if !filepath.IsLocal(name) || len(names) >= maxPaths {
					partial = true
					continue
				}
				names[name] = true
			}
		}
	} else {
		count := 0
		err := filepath.WalkDir(cwd, func(path string, e fs.DirEntry, err error) error {
			if ctx.Err() != nil || count >= maxPaths {
				partial = true
				return fs.SkipAll
			}
			if err != nil {
				partial = true
				return nil
			}
			if path == cwd {
				return nil
			}
			count++
			if e.IsDir() {
				switch e.Name() {
				case ".git", "node_modules", "target", "vendor", ".build-cache", "__pycache__", ".venv":
					return fs.SkipDir
				}
				return nil
			}
			if !e.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(cwd, path)
			if err == nil {
				names[filepath.ToSlash(rel)] = true
			}
			return err
		})
		partial = partial || err != nil
	}
	result := make([]string, 0, len(names))
	for name := range names {
		result = append(result, name)
	}
	sort.Strings(result)
	return result, partial
}

func captureBaseline(ctx context.Context, cwd string) *worktreeSnapshot {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	snap := &worktreeSnapshot{files: make(map[string]fileSample)}
	out, err := git(ctx, cwd, 256, "rev-parse", "--is-inside-work-tree")
	snap.git = err == nil && strings.TrimSpace(string(out)) == "true"
	if snap.git {
		// An explicitly selected, ignored directory (e.g. a scratch workspace
		// inside a larger repository) is invisible to git ls-files and diff.
		_, err := git(ctx, cwd, 256, "check-ignore", "--quiet", "--", ".")
		snap.git = err != nil
	}
	if snap.git {
		head, _ := git(ctx, cwd, 256, "rev-parse", "--verify", "HEAD")
		snap.head = strings.TrimSpace(string(head))
	}
	paths, partial := fileNames(ctx, cwd, snap.git, snap.head)
	snap.partial = partial
	root, err := os.OpenRoot(cwd)
	if err != nil {
		snap.partial = true
		return snap
	}
	defer root.Close()
	size := 0
	for _, name := range paths {
		if ctx.Err() != nil {
			snap.partial = true
			break
		}
		f := sample(root, name)
		if size+len(f.data) > maxSnapshot {
			f.data = nil
			f.unavailable = true
			snap.partial = true
		}
		size += len(f.data)
		snap.files[name] = f
	}
	return snap
}

func changesSince(ctx context.Context, cwd string, base *worktreeSnapshot) ([]harness.ExternalFileChange, string) {
	if base == nil {
		return nil, "缺少任务开始时的工作区快照"
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	paths, partial := fileNames(ctx, cwd, base.git, base.head)
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		seen[p] = true
	}
	for p := range base.files {
		if !seen[p] {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	root, err := os.OpenRoot(cwd)
	if err != nil {
		return nil, "无法读取任务工作目录"
	}
	defer root.Close()
	var changes []harness.ExternalFileChange
	budget := 48 << 10
	previewLimited := false
	for _, name := range paths {
		if len(changes) >= 64 || ctx.Err() != nil {
			partial = true
			break
		}
		before, known := base.files[name]
		if !known && base.partial {
			partial = true
			continue
		}
		if !known && base.git && base.head != "" {
			spec := base.head + ":./" + name
			blob, blobErr := git(ctx, cwd, maxSample, "cat-file", "blob", spec)
			if blobErr == nil {
				before = fileSample{data: blob, exists: true, size: int64(len(blob))}
			} else if _, existsErr := git(ctx, cwd, 256, "cat-file", "-e", spec); existsErr == nil {
				before = fileSample{exists: true, unavailable: true}
			}
		}
		after := sample(root, name)
		if before.unavailable || after.unavailable {
			partial = true
			if before.exists == after.exists && (before.size == after.size || before.size == 0) {
				continue
			}
		} else if before.exists == after.exists && bytes.Equal(before.data, after.data) {
			continue
		}
		kind := "modified"
		if !before.exists {
			kind = "added"
		} else if !after.exists {
			kind = "deleted"
		}
		c := harness.ExternalFileChange{Path: clip(name, 1024), Kind: kind}
		if !before.unavailable && !after.unavailable && utf8.Valid(before.data) && utf8.Valid(after.data) && !bytes.ContainsRune(before.data, 0) && !bytes.ContainsRune(after.data, 0) {
			if budget > 0 {
				diff := textDelta(before.data, after.data)
				limit := min(budget, 12<<10)
				c.Diff = clip(diff, limit)
				budget -= len(c.Diff)
				previewLimited = previewLimited || len(diff) > limit
			} else {
				previewLimited = true
			}
		}
		changes = append(changes, c)
	}
	var notes []string
	if base.partial || partial {
		notes = append(notes, "部分文件不可读、过大或超过快照范围")
	}
	if previewLimited {
		notes = append(notes, "部分文本差异超过预览上限")
	}
	return changes, strings.Join(notes, "。")
}

// A single bounded hunk from two worktree versions. No checkout, index or
// object is written to the user's repository.
func textDelta(before, after []byte) string {
	a, b := strings.SplitAfter(string(before), "\n"), strings.SplitAfter(string(after), "\n")
	if a[len(a)-1] == "" {
		a = a[:len(a)-1]
	}
	if b[len(b)-1] == "" {
		b = b[:len(b)-1]
	}
	start := 0
	for start < len(a) && start < len(b) && a[start] == b[start] {
		start++
	}
	endA, endB := len(a), len(b)
	for endA > start && endB > start && a[endA-1] == b[endB-1] {
		endA--
		endB--
	}
	var out strings.Builder
	hunkStart := func(end int) int {
		if start == end {
			return start
		}
		return start + 1
	}
	fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", hunkStart(endA), endA-start, hunkStart(endB), endB-start)
	for _, part := range []struct {
		prefix string
		lines  []string
	}{{"-", a[start:endA]}, {"+", b[start:endB]}} {
		for _, line := range part.lines {
			out.WriteString(part.prefix)
			out.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				out.WriteString("\n\\ No newline at end of file\n")
			}
		}
	}
	return out.String()
}
