//go:build windows

package winsvc

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

var (
	dxgi                           = windows.NewLazySystemDLL("dxgi.dll")
	procCreateDXGIFactory1         = dxgi.NewProc("CreateDXGIFactory1")
	iidIDXGIFactory1               = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	errDXGINotFound        uintptr = 0x887A0002 // DXGI_ERROR_NOT_FOUND
)

// The methods' places in the interfaces' tables: IUnknown's three,
// IDXGIObject's four, then IDXGIFactory's five or IDXGIAdapter's three.
const (
	vtRelease        = 2
	vtEnumAdapters1  = 12 // IDXGIFactory1
	vtGetDesc1       = 10 // IDXGIAdapter1
	dxgiFlagSoftware = 2  // DXGI_ADAPTER_FLAG_SOFTWARE
)

// dxgiAdapterDesc1 is DXGI_ADAPTER_DESC1.
type dxgiAdapterDesc1 struct {
	Description           [128]uint16
	VendorID              uint32
	DeviceID              uint32
	SubSysID              uint32
	Revision              uint32
	DedicatedVideoMemory  uintptr
	DedicatedSystemMemory uintptr
	SharedSystemMemory    uintptr
	LUIDLow               uint32
	LUIDHigh              int32
	Flags                 uint32
}

// method is a COM object's method, by its place in the object's table.
func method(obj unsafe.Pointer, place int) uintptr {
	table := *(*unsafe.Pointer)(obj)
	return *(*uintptr)(unsafe.Add(table, place*int(unsafe.Sizeof(uintptr(0)))))
}

func comRelease(obj unsafe.Pointer) { _, _, _ = syscall.SyscallN(method(obj, vtRelease), uintptr(obj)) }

// gpuAdapters lists Windows' GPU adapters with DXGI.
func gpuAdapters() ([]wsl.GPUAdapter, error) {
	var factory unsafe.Pointer
	if hr, _, _ := procCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidIDXGIFactory1)), uintptr(unsafe.Pointer(&factory))); hr != 0 {
		return nil, fmt.Errorf("CreateDXGIFactory1: HRESULT %#x", hr)
	}
	defer comRelease(factory)
	var out []wsl.GPUAdapter
	for i := uintptr(0); ; i++ {
		var adapter unsafe.Pointer
		hr, _, _ := syscall.SyscallN(method(factory, vtEnumAdapters1), uintptr(factory), i, uintptr(unsafe.Pointer(&adapter)))
		if hr == errDXGINotFound {
			return out, nil
		}
		if hr != 0 {
			return nil, fmt.Errorf("IDXGIFactory1::EnumAdapters1: HRESULT %#x", hr)
		}
		var d dxgiAdapterDesc1
		hr, _, _ = syscall.SyscallN(method(adapter, vtGetDesc1), uintptr(adapter), uintptr(unsafe.Pointer(&d)))
		comRelease(adapter)
		if hr != 0 {
			return nil, fmt.Errorf("IDXGIAdapter1::GetDesc1: HRESULT %#x", hr)
		}
		out = append(out, wsl.GPUAdapter{
			Name:        windows.UTF16ToString(d.Description[:]),
			VendorID:    d.VendorID,
			LUID:        wsl.LUID{High: uint32(d.LUIDHigh), Low: d.LUIDLow}, //nolint:gosec // a LUID's bits
			DedicatedMB: int(d.DedicatedVideoMemory >> 20),                  //nolint:gosec // megabytes fit
			Software:    d.Flags&dxgiFlagSoftware != 0,
		})
	}
}
