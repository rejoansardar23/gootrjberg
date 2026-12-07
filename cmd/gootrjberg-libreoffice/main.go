package main

import (
	gotenbergcmd "github.com/rejoansardar23/gootrjberg/v9/cmd"
	// gootrjberg modules (LibreOffice variant — no Chromium).
	_ "github.com/rejoansardar23/gootrjberg/v9/pkg/standard/libreoffice"
)

func main() {
	gotenbergcmd.Run()
}
