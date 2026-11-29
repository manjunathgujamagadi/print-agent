//go:build !windows

package main

import (
	"os/exec"
	"runtime"
)

// Double-click setup is a Windows thing; elsewhere run "print-agent setup".
func launchedByDoubleClick() bool { return false }

// Linux and macOS print PDFs through CUPS, so no helper is needed.
func ensurePDFHelper(string) error { return nil }

func createShortcut(string) error { return nil }

func openBrowser(url string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", url).Start()
	}
	return exec.Command("xdg-open", url).Start()
}
