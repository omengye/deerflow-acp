// Build the isolated legacy database converter from the pinned transition
// commit. Run from a checkout with that commit available locally. The main
// module and the production server never link the retired engine.
package main

import (
	"archive/zip"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const transition = "84717323cccc1767f16c9c4f64b8fddc56788b5d"

func main() {
	defaultRef := strings.TrimSpace(os.Getenv("DEERFLOW_CONVERTER_REF"))
	if defaultRef == "" {
		defaultRef = transition
	}
	out := flag.String("out", "", "new converter executable path")
	ref := flag.String("ref", defaultRef, "git ref or commit for the transition converter source")
	flag.Parse()
	if err := build(*out, *ref); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func build(out, ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		ref = transition
	}
	if flag.NArg() != 0 {
		return errors.New("unexpected arguments")
	}
	if out == "" {
		out = "deerflow-engine-converter"
		if runtime.GOOS == "windows" {
			out += ".exe"
		}
	}
	target, err := filepath.Abs(out)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("select a new output path: %s", target)
	}
	temp, err := os.MkdirTemp("", "df-offline-converter-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	source := filepath.Join(temp, "src.zip")
	repo, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return err
	}
	archive := exec.Command("git", "archive", "--format=zip", "--output="+source, ref+":go-harness")
	archive.Dir = strings.TrimSpace(string(repo))
	archive.Stderr = os.Stderr
	if err = archive.Run(); err != nil {
		return fmt.Errorf("the local checkout must contain transition ref %s: %w", ref, err)
	}
	z, err := zip.OpenReader(source)
	if err != nil {
		return err
	}
	defer z.Close()
	root, err := os.OpenRoot(temp)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, file := range z.File {
		name := filepath.FromSlash(file.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid source path %q", name)
		}
		if file.FileInfo().IsDir() {
			continue
		}
		if !file.Mode().IsRegular() {
			return fmt.Errorf("unsupported archive entry %q", name)
		}
		if err = root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		data, err := fs.ReadFile(z, file.Name)
		if err != nil {
			return err
		}
		if err = root.WriteFile(name, data, 0600); err != nil {
			return err
		}
	}
	if _, err := root.Stat("go.mod"); err != nil {
		return fmt.Errorf("transition module not found: %w", err)
	}
	cmd := exec.Command("go", "build", "-mod=readonly", "-buildvcs=false", "-o", target, "./cmd/deerflow-engine-migrate")
	cmd.Dir = temp
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err = cmd.Run(); err != nil {
		return err
	}
	shortRef := ref
	if len(shortRef) > 12 {
		shortRef = shortRef[:12]
	}
	fmt.Printf("Built %s from %s\n", target, shortRef)
	return nil
}
