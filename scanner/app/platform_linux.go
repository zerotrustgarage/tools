//go:build linux

package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/linux"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed winres/icon.png
var icon []byte

func platformOptions(o *options.App) {
	o.Linux = &linux.Options{
		Icon: icon,
		// Matches the .desktop file's StartupWMClass so the dock groups the window with its launcher.
		ProgramName: "ztg-scanner-desktop",
		// Software rendering when the GPU stack cannot be trusted (remote sessions, VMs) is
		// WebKitGTK's own choice; OnDemand leaves it to WebKitGTK.
		WebviewGpuPolicy: linux.WebviewGpuPolicyOnDemand,
	}
}

// installed reports whether path is a regular file with an execute bit.
func installed(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func (p wailsPlatform) Launch(action, ip string) (string, error) {
	program, args, interactive, err := linuxActionCommand(action, ip, installed)
	if err != nil {
		return "", err
	}
	if interactive {
		if err := startDetached(program, args); err != nil {
			return "", fmt.Errorf("could not launch the installed %s client: %w", action, err)
		}
		return "Opened the installed " + action + " client for " + ip, nil
	}
	ctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s: %w\n%s", action, err, output.String())
	}
	return output.String(), nil
}

// startDetached runs program with an exact argument vector, never through a
// shell, in its own session so it outlives Scanner and gets no terminal of
// Scanner's. Standard input and output are /dev/null; the program is reaped
// in the background and its exit status is not reported.
func startDetached(program string, args []string) error {
	cmd := exec.Command(program, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

// LaunchProgram starts a technician-defined "Open with" program (SC10). The
// path passed the Linux rules in internal/openwith; it must also be an
// installed executable now. It runs detached and its output is not captured.
func (p wailsPlatform) LaunchProgram(argv []string) error {
	if len(argv) == 0 {
		return errors.New("no program to start")
	}
	if !installed(argv[0]) {
		return errors.New("no executable program was found at the saved path; check the command in Open with settings")
	}
	if err := startDetached(argv[0], argv[1:]); err != nil {
		return fmt.Errorf("could not start the program: %w", err)
	}
	return nil
}

// Alert sends a desktop notification through Wails (the freedesktop
// notification service on the session bus) when toast is set. Linux has no
// portable taskbar flash; the frontend's banner and window title change are
// the notice of record. The text is built in internal/schedule from counts and
// addresses only.
func (p wailsPlatform) Alert(title, body string, toast bool) {
	if !toast || p.toast == nil {
		return
	}
	p.toast.once.Do(func() { p.toast.err = runtime.InitializeNotifications(p.ctx) })
	if p.toast.err != nil {
		return
	}
	_ = runtime.SendNotification(p.ctx, runtime.NotificationOptions{ID: "ztg-scanner-new-devices", Title: title, Body: body})
}

// powerProfiles are the D-Bus names of power-profiles-daemon, current and
// legacy. Ubuntu 24.04 and Debian 13 answer on both.
var powerProfiles = []struct{ name, path string }{
	{"org.freedesktop.UPower.PowerProfiles", "/org/freedesktop/UPower/PowerProfiles"},
	{"net.hadess.PowerProfiles", "/net/hadess/PowerProfiles"},
}

// PowerSaving reports whether the desktop's power saver profile is on: the
// "power-saver" profile of power-profiles-daemon (the GNOME and KDE power
// mode), or else a firmware platform profile of "low-power". False when
// neither is available. Each check is bounded so a stalled bus never delays a
// scheduled cycle by more than a second.
func (wailsPlatform) PowerSaving() bool {
	if profile, ok := activePowerProfile(); ok {
		return profile == "power-saver"
	}
	b, err := os.ReadFile("/sys/firmware/acpi/platform_profile")
	return err == nil && strings.TrimSpace(string(b)) == "low-power"
}

func activePowerProfile() (string, bool) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return "", false
	}
	for _, pp := range powerProfiles {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		var v dbus.Variant
		err := conn.Object(pp.name, dbus.ObjectPath(pp.path)).
			CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, pp.name, "ActiveProfile").Store(&v)
		cancel()
		if err != nil {
			continue
		}
		if s, ok := v.Value().(string); ok {
			return s, true
		}
	}
	return "", false
}
