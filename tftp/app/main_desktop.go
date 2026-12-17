//go:build windows || linux

package main

import (
	"context"
	"embed"
	"io/fs"
	"log"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:frontend
var assets embed.FS

type wailsPlatform struct{ ctx context.Context }

func (p wailsPlatform) Directory() (string, error) {
	return runtime.OpenDirectoryDialog(p.ctx, runtime.OpenDialogOptions{Title: "Choose a folder"})
}
func (p wailsPlatform) OpenFile() (string, error) {
	return runtime.OpenFileDialog(p.ctx, runtime.OpenDialogOptions{Title: "Choose a file"})
}
func (p wailsPlatform) SaveFile(name string) (string, error) {
	return runtime.SaveFileDialog(p.ctx, runtime.SaveDialogOptions{DefaultFilename: name, Title: "Export audit log"})
}
func (p wailsPlatform) SaveDownload() (string, error) {
	return runtime.SaveFileDialog(p.ctx, runtime.SaveDialogOptions{DefaultFilename: "download.bin", Title: "Save downloaded file"})
}

func main() {
	app := NewApp()
	frontend, err := fs.Sub(assets, "frontend")
	if err != nil {
		log.Fatal(err)
	}
	o := &options.App{
		Title:     "ZTG TFTP",
		Width:     1320,
		Height:    820,
		MinWidth:  960,
		MinHeight: 560,
		AssetServer: &assetserver.Options{
			Assets: frontend,
		},
		// The app draws its own title bar (frontend/index.html, #titlebar) so the whole window
		// follows the app's theme, as ZTG Scanner and ZTG Copy do. Frameless windows keep resizing;
		// platform window options are in options_windows.go and options_linux.go.
		Frameless:        true,
		CSSDragProperty:  "--wails-draggable",
		CSSDragValue:     "drag",
		BackgroundColour: &options.RGBA{R: 2, G: 12, B: 27, A: 255}, // ZTG bg (#020C1B); the frontend switches it with the theme
		OnStartup: func(ctx context.Context) {
			app.cancel()
			app.ctx, app.cancel = context.WithCancel(ctx)
			app.platform = wailsPlatform{ctx: ctx}
		},
		OnShutdown: func(context.Context) { app.shutdown() },
		Bind:       []interface{}{app},
	}
	platformOptions(o)
	if err := wails.Run(o); err != nil {
		log.Fatal(err)
	}
}
