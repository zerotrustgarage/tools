//go:build windows

package main

import (
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

func platformOptions(o *options.App) {
	o.Windows = &windows.Options{
		Theme:               windows.SystemDefault,
		DisableWindowIcon:   false,
		WebviewUserDataPath: "", // default per-user location
		// Keep the Windows 11 shadow and rounded corners on the frameless window.
		DisableFramelessWindowDecorations: false,
	}
}
