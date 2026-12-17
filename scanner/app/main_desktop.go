//go:build windows || linux

package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"sync"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:frontend
var assets embed.FS

// wailsPlatform adapts the Wails runtime to Platform.
type wailsPlatform struct {
	ctx   context.Context
	toast *toastState
}

func (p wailsPlatform) Emit(event string, data any) { runtime.EventsEmit(p.ctx, event, data) }

func (p wailsPlatform) SaveFile(defaultName, filterName, pattern string) (string, error) {
	return runtime.SaveFileDialog(p.ctx, runtime.SaveDialogOptions{
		DefaultFilename: defaultName,
		Title:           "Export scan results",
		Filters:         []runtime.FileFilter{{DisplayName: filterName, Pattern: pattern}},
	})
}

func (p wailsPlatform) OpenURL(url string) { runtime.BrowserOpenURL(p.ctx, url) }

func (p wailsPlatform) OpenFile(title, filterName, pattern string) (string, error) {
	return runtime.OpenFileDialog(p.ctx, runtime.OpenDialogOptions{Title: title, Filters: []runtime.FileFilter{{DisplayName: filterName, Pattern: pattern}}})
}

// toastState makes sure the Wails notification service is set up once, and only
// when a scheduled rescan first has something to announce with a desktop
// notification. On Windows, setting it up registers the app for notifications
// in the current user's registry (HKCU), so it is not done at startup; on Linux
// it connects to the session bus's notification service.
type toastState struct {
	once sync.Once
	err  error
}

func main() {
	app := NewApp()
	frontend, err := fs.Sub(assets, "frontend")
	if err != nil {
		log.Fatal(err)
	}
	o := &options.App{
		Title:     "ZTG Scanner",
		Width:     1320,
		Height:    820,
		MinWidth:  960,
		MinHeight: 560,
		AssetServer: &assetserver.Options{
			Assets: frontend,
		},
		// The app draws its own title bar (frontend/index.html, #titlebar) so the whole window
		// follows the app's theme. Frameless windows keep resizing; platform window options are
		// in platform_windows.go and platform_linux.go.
		Frameless:        true,
		CSSDragProperty:  "--wails-draggable",
		CSSDragValue:     "drag",
		BackgroundColour: &options.RGBA{R: 2, G: 12, B: 27, A: 255}, // ZTG bg (#020C1B); the frontend switches it with the theme
		OnStartup: func(ctx context.Context) {
			app.setPlatform(ctx, wailsPlatform{ctx: ctx, toast: &toastState{}})
		},
		OnShutdown: func(context.Context) { app.Shutdown() },
		OnBeforeClose: func(ctx context.Context) bool {
			if !app.UnsavedChanges() {
				return false
			}
			choice, err := runtime.MessageDialog(ctx, runtime.MessageDialogOptions{
				Type: runtime.WarningDialog, Title: "Unsaved scan", Message: "This scan has unsaved changes. Close without saving?",
				Buttons: []string{"Cancel", "Close without saving"}, DefaultButton: "Cancel", CancelButton: "Cancel",
			})
			return err != nil || choice != "Close without saving"
		},
		Bind: []interface{}{app},
	}
	platformOptions(o)
	if err := wails.Run(o); err != nil {
		log.Fatal(err)
	}
}
