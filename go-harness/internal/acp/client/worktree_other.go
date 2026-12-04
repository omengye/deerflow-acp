//go:build !windows

package client

import "os/exec"

func hideGitWindow(*exec.Cmd) {}

func processDirectory(path string) string { return path }

func normalizeGitPath(path string) string { return path }
