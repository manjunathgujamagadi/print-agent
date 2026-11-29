//go:build windows

package main

import (
	"archive/zip"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// launchedByDoubleClick tells whether Windows opened a new console window just
// for this program (double-clicked in Explorer or the Start menu), rather
// than it being run from a terminal: then the console has only this process.
func launchedByDoubleClick() bool {
	proc := syscall.NewLazyDLL("kernel32.dll").NewProc("GetConsoleProcessList")
	if proc.Find() != nil {
		return false
	}
	ids := make([]uint32, 4)
	n, _, _ := proc.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	return n == 1
}

// SumatraPDF prints PDFs silently; Windows has no built-in way to do that.
const sumatraVersion = "3.5.2"

// ensurePDFHelper puts SumatraPDF.exe in dir (next to print-agent.exe) unless it is there already.
func ensurePDFHelper(dir string) error {
	dst := filepath.Join(dir, "SumatraPDF.exe")
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	url := fmt.Sprintf("https://www.sumatrapdfreader.org/dl/rel/%s/SumatraPDF-%s-64.zip", sumatraVersion, sumatraVersion)
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download failed (%s)", resp.Status)
	}
	tmp, err := os.CreateTemp("", "sumatrapdf-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()

	zr, err := zip.OpenReader(tmp.Name())
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if !strings.HasSuffix(strings.ToLower(f.Name), ".exe") {
			continue
		}
		src, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.Create(dst + ".new")
		if err != nil {
			src.Close()
			return err
		}
		_, err = io.Copy(out, src)
		src.Close()
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		return os.Rename(dst+".new", dst)
	}
	return fmt.Errorf("SumatraPDF.exe wasn't in the download")
}

// createShortcut adds "Print Agent" to the Start menu; opening it shows the
// setup page again, to check or change the settings.
func createShortcut(exe string) error {
	lnk := filepath.Join(os.Getenv("APPDATA"), "Microsoft", "Windows", "Start Menu", "Programs", "Print Agent.lnk")
	_, err := powershell(fmt.Sprintf(`$s = (New-Object -ComObject WScript.Shell).CreateShortcut('%s')
$s.TargetPath = '%s'
$s.WorkingDirectory = '%s'
$s.Description = 'Print Agent: change settings or print a test page'
$s.Save()`, psQuote(lnk), psQuote(exe), psQuote(filepath.Dir(exe))))
	return err
}

func openBrowser(url string) error {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
}
