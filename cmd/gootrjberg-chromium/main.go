package main

import (
	gotenbergcmd "github.com/rejoansardar23/gootrjberg/v9/cmd"
	// gootrjberg modules (Chromium variant — no LibreOffice).
	_ "github.com/rejoansardar23/gootrjberg/v9/pkg/standard/chromium"
)

func main() {
	gotenbergcmd.Run()
}
