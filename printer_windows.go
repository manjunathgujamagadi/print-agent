//go:build windows

package main

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// On Windows the agent prints through a Windows printer, using SumatraPDF
// (downloaded by install.ps1 next to print-agent.exe) to print PDFs silently.
const queueName = "PrintAgent"

func powershell(script string) (string, error) {
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func listPrinters() ([]printerInfo, error) {
	out, err := powershell(`Get-Printer | ForEach-Object { $_.Name + "|" + $_.PortName }`)
	if err != nil {
		return nil, fmt.Errorf("could not list printers: %s", out)
	}
	return parseWindowsPrinters(out), nil
}

// setupPrinter reuses a Windows printer already installed for this IP, or
// adds one over IPP (Windows 10/11). Adding a printer needs administrator
// rights: when Windows refuses, it asks for them with the usual "Do you want to
// allow…" box, then checks the printer is there. Returns the printer's name.
func setupPrinter(ip string) (string, error) {
	find := fmt.Sprintf(`
$ip = '%s'; $name = '%s'
$ports = Get-PrinterPort | Where-Object { $_.PrinterHostAddress -eq $ip -or $_.Name -like "*$ip*" } | ForEach-Object Name
$existing = Get-Printer | Where-Object { $ports -contains $_.PortName -or $_.PortName -like "*$ip*" -or $_.Name -eq $name } | Select-Object -First 1
if ($existing) { $existing.Name }`, psQuote(ip), queueName)
	if out, err := powershell(find); err == nil && out != "" {
		return lastLine(out), nil
	}

	add := fmt.Sprintf(`Add-Printer -Name '%s' -IppURL 'http://%s:631/ipp/print' -ErrorAction Stop`, queueName, psQuote(ip))
	out, err := powershell(add)
	if err != nil && accessDenied(out) {
		// Ask Windows for administrator rights for this one command.
		out, err = powershell(fmt.Sprintf(`$p = Start-Process powershell -Verb RunAs -Wait -PassThru -WindowStyle Hidden `+
			`-ArgumentList '-NoProfile','-NonInteractive','-ExecutionPolicy','Bypass','-EncodedCommand','%s'
exit $p.ExitCode`, encodedCommand(add)))
		if err != nil && strings.Contains(strings.ToLower(out), "canceled by the user") {
			return "", fmt.Errorf("Windows asked for permission to add the printer and it wasn't given. " +
				"Click Try again, and click Yes when Windows asks \"Do you want to allow this app to make changes?\"")
		}
	}
	if name, ferr := powershell(fmt.Sprintf(`(Get-Printer -Name '%s' -ErrorAction Stop).Name`, queueName)); ferr == nil && name != "" {
		return lastLine(name), nil
	}
	reason := "Windows said: " + firstLine(out)
	if out == "" {
		reason = "Windows didn't add it"
	}
	if accessDenied(out) {
		reason = "Windows needs an administrator to add printers on this computer"
	}
	return "", fmt.Errorf("couldn't add the printer at %s automatically (%s). Add it once yourself: Windows Settings > "+
		"Bluetooth & devices > Printers & scanners > Add device (or 'Add manually' > 'Add a printer using an IP address' "+
		"with %s). Then open this setup again and choose it from the list", ip, reason, ip)
}

// printFile prints through SumatraPDF and returns the file's name, which is
// the document name of the Windows print job.
func printFile(c *Config, path, title string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	sumatra := filepath.Join(filepath.Dir(exe), "SumatraPDF.exe")
	if _, err := os.Stat(sumatra); err != nil {
		return "", fmt.Errorf("SumatraPDF.exe is missing next to print-agent.exe; run the installer again")
	}
	out, err := exec.Command(sumatra, "-print-to", c.PrinterName, "-print-settings", "fit", "-silent", path).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("SumatraPDF: %v %s", err, strings.TrimSpace(string(out)))
	}
	return filepath.Base(path), nil
}

// psQuote quotes a value for a single-quoted PowerShell string.
func psQuote(s string) string { return strings.ReplaceAll(s, "'", "''") }

// jobState tells whether a print job is still in the Windows print queue,
// and what is wrong with the printer if something is.
func jobState(c *Config, job string) (busy bool, problem string) {
	if job == "" {
		return false, ""
	}
	out, err := powershell(fmt.Sprintf(`Get-PrintJob -PrinterName '%s' | Where-Object { $_.DocumentName -like '*%s*' } | ForEach-Object { [string]$_.JobStatus }`,
		psQuote(c.PrinterName), psQuote(job)))
	if err != nil || out == "" {
		return false, ""
	}
	_, problem = printerHealth(c)
	if problem == "" && (strings.Contains(out, "Error") || strings.Contains(out, "Blocked") || strings.Contains(out, "UserIntervention")) {
		problem = "Printer error (" + out + ")"
	}
	return true, problem
}

// printerHealth returns "ready", "printing", "problem" or "missing", and the
// problem in plain words.
func printerHealth(c *Config) (state, problem string) {
	out, err := powershell(fmt.Sprintf(`[string](Get-Printer -Name '%s' -ErrorAction Stop).PrinterStatus`, psQuote(c.PrinterName)))
	if err != nil || out == "" {
		return "missing", "Not found on this computer"
	}
	state, problem = windowsPrinterHealth(out)
	if p := connectionProblem(c); p != "" {
		state, problem = "problem", p
	}
	return state, problem
}

// printerDeviceURI describes the printer's port as a URI, e.g.
// socket://192.168.1.5:9100 for a TCP/IP port, or the URL of an IPP port.
// USB and WSD ports give "", and Windows' own status covers them.
func printerDeviceURI(c *Config) string {
	out, err := powershell(fmt.Sprintf(`$p = Get-Printer -Name '%s' -ErrorAction Stop
$port = Get-PrinterPort -Name $p.PortName -ErrorAction SilentlyContinue
if ($port.PrinterHostAddress) { 'socket://' + $port.PrinterHostAddress + ':' + $port.PortNumber } else { $p.PortName }`, psQuote(c.PrinterName)))
	if err != nil {
		return ""
	}
	if ip, ok := strings.CutPrefix(out, "IP_"); ok && net.ParseIP(ip) != nil {
		return "socket://" + ip + ":9100"
	}
	if strings.Contains(out, "://") {
		return out
	}
	return ""
}

func recoverPrinter(c *Config) {}

func printerStatus(c *Config) string {
	out, err := powershell(fmt.Sprintf(`(Get-Printer -Name '%s').PrinterStatus`, c.PrinterName))
	if err != nil || out == "" {
		return "not found"
	}
	return out
}

func removePrinter(c *Config) {
	if c.PrinterName == queueName {
		_, _ = powershell(fmt.Sprintf(`Remove-Printer -Name '%s'`, queueName))
	}
}
