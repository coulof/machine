package hyperv

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/rancher/machine/libmachine/log"
	machinessh "github.com/rancher/machine/libmachine/ssh"
)

var powershell string

var (
	ErrPowerShellNotFound = errors.New("Powershell was not found in the path")
	ErrNotAdministrator   = errors.New("Hyper-v commands have to be run as an Administrator")
	ErrNotInstalled       = errors.New("Hyper-V PowerShell Module is not available")
)

func init() {
	powershell, _ = exec.LookPath("powershell.exe")
}

// PowerShellExecutor abstracts command execution so the Hyper-V driver can run
// PowerShell commands either locally (when running on the Hyper-V host) or
// remotely over SSH (when running from Rancher on Linux).
type PowerShellExecutor interface {
	// CmdOut executes a PowerShell command and returns its stdout.
	CmdOut(args ...string) (string, error)
	// Cmd executes a PowerShell command, discarding stdout.
	Cmd(args ...string) error
	// IsLocal returns true if commands run on the local machine.
	IsLocal() bool
}

// --- Local executor (original behavior) ---

type localExecutor struct{}

func (e *localExecutor) CmdOut(args ...string) (string, error) {
	args = append([]string{"-NoProfile", "-NonInteractive"}, args...)
	cmd := exec.Command(powershell, args...)
	log.Debugf("[local executing ==>] : %v %v", powershell, strings.Join(args, " "))
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	log.Debugf("[stdout =====>] : %s", stdout.String())
	log.Debugf("[stderr =====>] : %s", stderr.String())
	return stdout.String(), err
}

func (e *localExecutor) Cmd(args ...string) error {
	_, err := e.CmdOut(args...)
	return err
}

func (e *localExecutor) IsLocal() bool { return true }

// --- SSH remote executor ---

type sshExecutor struct {
	host    string
	port    int
	user    string
	keyPath string
}

func newSSHExecutor(host string, port int, user, keyPath string) *sshExecutor {
	return &sshExecutor{
		host:    host,
		port:    port,
		user:    user,
		keyPath: keyPath,
	}
}

func (e *sshExecutor) getClient() (machinessh.Client, error) {
	auth := &machinessh.Auth{
		Keys: []string{e.keyPath},
	}
	return machinessh.NewNativeClient(e.user, e.host, e.port, auth)
}

func (e *sshExecutor) CmdOut(args ...string) (string, error) {
	client, err := e.getClient()
	if err != nil {
		return "", fmt.Errorf("SSH connection to %s:%d failed: %w", e.host, e.port, err)
	}

	// Build a PowerShell command string for remote execution.
	// On Windows with OpenSSH, the default shell can be configured to be
	// PowerShell. We invoke powershell.exe explicitly to be safe.
	psCmd := fmt.Sprintf("powershell.exe -NoProfile -NonInteractive -Command \"%s\"",
		escapeForRemote(strings.Join(args, " ")))

	log.Debugf("[SSH executing ==>] : %s@%s:%d %s", e.user, e.host, e.port, psCmd)

	output, err := client.Output(psCmd)
	log.Debugf("[SSH stdout =====>] : %s", output)
	if err != nil {
		return output, fmt.Errorf("remote PowerShell command failed: %w", err)
	}

	return output, nil
}

func (e *sshExecutor) Cmd(args ...string) error {
	_, err := e.CmdOut(args...)
	return err
}

func (e *sshExecutor) IsLocal() bool { return false }

// escapeForRemote escapes double quotes and dollar signs for passing
// a PowerShell command through SSH as a double-quoted string.
func escapeForRemote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

// --- Package-level helpers (backward-compatible, used by functions that
//     don't yet have access to the driver's executor) ---

func cmdOut(args ...string) (string, error) {
	e := &localExecutor{}
	return e.CmdOut(args...)
}

func cmd(args ...string) error {
	_, err := cmdOut(args...)
	return err
}

// --- Utility functions ---

func parseLines(stdout string) []string {
	resp := []string{}

	s := bufio.NewScanner(strings.NewReader(stdout))
	for s.Scan() {
		resp = append(resp, s.Text())
	}

	return resp
}

func hypervAvailable() error {
	stdout, err := cmdOut("@(Get-Module -ListAvailable hyper-v).Name | Get-Unique")
	if err != nil {
		return err
	}

	resp := parseLines(stdout)
	if len(resp) < 1 || resp[0] != "Hyper-V" {
		return ErrNotInstalled
	}

	return nil
}

func isAdministrator() (bool, error) {
	hypervAdmin := isHypervAdministrator()

	if hypervAdmin {
		return true, nil
	}

	windowsAdmin, err := isWindowsAdministrator()

	if err != nil {
		return false, err
	}

	return windowsAdmin, nil
}

func isHypervAdministrator() bool {
	stdout, err := cmdOut(`@([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole("S-1-5-32-578")`)
	if err != nil {
		log.Debug(err)
		return false
	}

	resp := parseLines(stdout)
	return resp[0] == "True"
}

func isWindowsAdministrator() (bool, error) {
	stdout, err := cmdOut(`@([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole] "Administrator")`)
	if err != nil {
		return false, err
	}

	resp := parseLines(stdout)
	return resp[0] == "True", nil
}

// Remote-aware variants of the admin checks.

func (d *Driver) hypervAvailableRemote() error {
	stdout, err := d.exec.CmdOut("@(Get-Module -ListAvailable hyper-v).Name | Get-Unique")
	if err != nil {
		return err
	}

	resp := parseLines(stdout)
	if len(resp) < 1 || resp[0] != "Hyper-V" {
		return ErrNotInstalled
	}

	return nil
}

func (d *Driver) isAdministratorRemote() (bool, error) {
	stdout, err := d.exec.CmdOut(`@([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole("S-1-5-32-578")`)
	if err != nil {
		// If Hyper-V admin check fails, try Windows admin
		log.Debug(err)
	} else {
		resp := parseLines(stdout)
		if len(resp) > 0 && resp[0] == "True" {
			return true, nil
		}
	}

	stdout, err = d.exec.CmdOut(`@([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole] "Administrator")`)
	if err != nil {
		return false, err
	}

	resp := parseLines(stdout)
	return len(resp) > 0 && resp[0] == "True", nil
}

func quote(text string) string {
	return fmt.Sprintf("'%s'", text)
}

func toMb(value int) string {
	return fmt.Sprintf("%dMB", value)
}
