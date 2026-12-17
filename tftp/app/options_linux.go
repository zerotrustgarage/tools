//go:build linux

package main

import (
	_ "embed"

	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/linux"
)

//go:embed winres/icon.png
var icon []byte

func platformOptions(o *options.App) {
	o.Linux = &linux.Options{
		Icon: icon,
		// Matches the .desktop file's StartupWMClass so the dock groups the window with its launcher.
		ProgramName: "ztg-tftp-desktop",
		// Software rendering when the GPU stack cannot be trusted (remote sessions, VMs) is
		// WebKitGTK's own choice; OnDemand leaves it to WebKitGTK.
		WebviewGpuPolicy: linux.WebviewGpuPolicyOnDemand,
	}
}
