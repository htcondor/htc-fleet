//go:build windows

package tray

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows/registry"
)

// Where the tray keeps the person's choice, under HKEY_CURRENT_USER: the
// value OpenAtSignIn, 0 when they turned Open at sign-in off. Without it the
// tray opens at sign-in.
const (
	choiceKey   = `Software\HTC Fleet\Tray`
	choiceValue = "OpenAtSignIn"
)

// programKey is where the MSI writes the path of htc-wsl.exe, under
// HKEY_LOCAL_MACHINE.
const (
	programKey   = `SOFTWARE\HTC Fleet`
	programValue = "Program"
)

// themeKey says, under HKEY_CURRENT_USER, whether the taskbar is light.
const (
	themeKey   = `Software\Microsoft\Windows\CurrentVersion\Themes\Personalize`
	themeValue = "SystemUsesLightTheme"
)

// openAtSignIn says whether the person leaves Open at sign-in on.
func openAtSignIn() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, choiceKey, registry.QUERY_VALUE)
	if err != nil {
		return true
	}
	defer func() { _ = k.Close() }()
	v, _, err := k.GetIntegerValue(choiceValue)
	return err != nil || v != 0
}

// setOpenAtSignIn keeps the person's choice.
func setOpenAtSignIn(on bool) error {
	if on {
		k, err := registry.OpenKey(registry.CURRENT_USER, choiceKey, registry.SET_VALUE)
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		defer func() { _ = k.Close() }()
		if err := k.DeleteValue(choiceValue); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, choiceKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	return k.SetDWordValue(choiceValue, 0)
}

// lightTaskbar says whether the taskbar is light, so that the icon's mark is
// dark.
func lightTaskbar() bool {
	k, err := registry.OpenKey(registry.CURRENT_USER, themeKey, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	defer func() { _ = k.Close() }()
	v, _, err := k.GetIntegerValue(themeValue)
	return err == nil && v != 0
}

// program is htc-wsl.exe, as the MSI recorded it.
func program() (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, programKey, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return "", fmt.Errorf("HKEY_LOCAL_MACHINE\\%s: %w", programKey, err)
	}
	defer func() { _ = k.Close() }()
	p, _, err := k.GetStringValue(programValue)
	if err != nil {
		return "", fmt.Errorf("HKEY_LOCAL_MACHINE\\%s, %s: %w", programKey, programValue, err)
	}
	return p, nil
}
