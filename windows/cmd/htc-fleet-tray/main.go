// Command htc-fleet-tray is the icon in Windows' notification area that shows
// how the PC lends its time, and what the person at the screen may do about
// it. The MSI starts it at each sign-in with -signin; the Start menu starts it
// without.
package main

// The manifest and the icons go into htc-fleet-tray.exe through
// rsrc_windows_amd64.syso.
//go:generate go run ../../tools/tray-icons -o icons
//go:generate go run ../../tools/rsrc -manifest htc-fleet-tray.manifest -icon 1=icons/app.ico -icon 101=icons/lending-dark.ico -icon 102=icons/paused-dark.ico -icon 103=icons/not-working-dark.ico -icon 104=icons/not-connected-dark.ico -icon 105=icons/waiting-dark.ico -icon 111=icons/lending-light.ico -icon 112=icons/paused-light.ico -icon 113=icons/not-working-light.ico -icon 114=icons/not-connected-light.ico -icon 115=icons/waiting-light.ico -o rsrc_windows_amd64.syso

import "os"

func main() { os.Exit(run(os.Args[1:])) }
