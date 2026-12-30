//go:build windows

package tray

import (
	"testing"
	"unsafe"
)

// The structures have the sizes and offsets of 64-bit Windows'.
func TestStructures(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("not a 64-bit platform")
	}
	var n notifyIconData
	for _, c := range []struct {
		name      string
		got, want uintptr
	}{
		{"sizeof NOTIFYICONDATAW", unsafe.Sizeof(n), 976},
		{"hWnd", unsafe.Offsetof(n.wnd), 8},
		{"uCallbackMessage", unsafe.Offsetof(n.callbackMessage), 24},
		{"hIcon", unsafe.Offsetof(n.icon), 32},
		{"szTip", unsafe.Offsetof(n.tip), 40},
		{"dwState", unsafe.Offsetof(n.state), 296},
		{"szInfo", unsafe.Offsetof(n.info), 304},
		{"uVersion", unsafe.Offsetof(n.version), 816},
		{"szInfoTitle", unsafe.Offsetof(n.infoTitle), 820},
		{"dwInfoFlags", unsafe.Offsetof(n.infoFlags), 948},
		{"guidItem", unsafe.Offsetof(n.guidItem), 952},
		{"hBalloonIcon", unsafe.Offsetof(n.balloonIcon), 968},
		{"sizeof WNDCLASSEXW", unsafe.Sizeof(wndClassEx{}), 80},
		{"lpszClassName", unsafe.Offsetof(wndClassEx{}.className), 64},
		{"sizeof MSG", unsafe.Sizeof(msg{}), 48},
		{"MSG.wParam", unsafe.Offsetof(msg{}.wParam), 16},
		{"MSG.pt", unsafe.Offsetof(msg{}.pt), 36},
	} {
		if c.got != c.want {
			t.Errorf("%s: %d, want %d", c.name, c.got, c.want)
		}
	}
}
