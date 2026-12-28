package setup

import "encoding/binary"

// TASKDIALOGCONFIG and TASKDIALOG_BUTTON, as commctrl.h declares them for
// 64-bit Windows: packed, with no padding, which Go's structs cannot say.
// The pointers are addresses that the caller keeps alive.
type taskDialogConfig struct {
	parent, instance       uintptr
	flags, commonButtons   uint32
	title, mainIcon        uintptr
	instruction, content   uintptr
	numButtons             uint32
	buttons                uintptr
	defaultButton          int32
	expandedInformation    uintptr
	expandedControlText    uintptr
	collapsedControlText   uintptr
	footer                 uintptr
	callback, callbackData uintptr
}

const (
	taskDialogConfigSize = 160
	taskDialogButtonSize = 12
)

// bytes returns the TASKDIALOGCONFIG.
func (c *taskDialogConfig) bytes() []byte {
	b := make([]byte, taskDialogConfigSize)
	le := binary.LittleEndian
	ptr := func(at int, p uintptr) { le.PutUint64(b[at:], uint64(p)) }
	le.PutUint32(b[0:], taskDialogConfigSize) // cbSize
	ptr(4, c.parent)
	ptr(12, c.instance)
	le.PutUint32(b[20:], c.flags)
	le.PutUint32(b[24:], c.commonButtons)
	ptr(28, c.title)
	ptr(36, c.mainIcon)
	ptr(44, c.instruction)
	ptr(52, c.content)
	le.PutUint32(b[60:], c.numButtons)
	ptr(64, c.buttons)
	le.PutUint32(b[72:], uint32(c.defaultButton)) //nolint:gosec // a button's id
	// No radio buttons (76, 80, 88) and no check box (92).
	ptr(100, c.expandedInformation)
	ptr(108, c.expandedControlText)
	ptr(116, c.collapsedControlText)
	// No footer icon (124).
	ptr(132, c.footer)
	ptr(140, c.callback)
	ptr(148, c.callbackData)
	// cxWidth (156) 0: Windows picks the width.
	return b
}

// taskDialogButtons returns an array of TASKDIALOG_BUTTON.
func taskDialogButtons(ids []int32, texts []uintptr) []byte {
	b := make([]byte, taskDialogButtonSize*len(ids))
	for i, id := range ids {
		binary.LittleEndian.PutUint32(b[i*taskDialogButtonSize:], uint32(id))         //nolint:gosec // a button's id
		binary.LittleEndian.PutUint64(b[i*taskDialogButtonSize+4:], uint64(texts[i])) // pszButtonText
	}
	return b
}
