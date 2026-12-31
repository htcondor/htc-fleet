package sandbox

/*
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

typedef int (*sandbox_init_fn)(const char *profile, uint64_t flags, const char *const parameters[], char **errorbuf);
typedef void (*sandbox_free_fn)(char *errorbuf);

// sandbox_enter looks the interface up when it is called, so that a macOS
// without it still loads the program. It returns -2 if there is none.
static int sandbox_enter(const char *name, const char *profile, const char *const parameters[], char **why) {
	sandbox_init_fn init = (sandbox_init_fn)dlsym(RTLD_DEFAULT, name);
	if (init == NULL) return -2;
	return init(profile, 0, parameters, why);
}

static int sandbox_has(const char *name) {
	return dlsym(RTLD_DEFAULT, name) != NULL;
}

static void sandbox_free(char *why) {
	sandbox_free_fn f = (sandbox_free_fn)dlsym(RTLD_DEFAULT, "sandbox_free_error");
	if (f != NULL && why != NULL) f(why);
}
*/
import "C"

import (
	"errors"
	"unsafe"
)

// initName is the function that confines a process. A test changes it.
var initName = "sandbox_init_with_parameters"

// Available says whether this macOS has the function that Enter calls.
func Available() error {
	fn := C.CString(initName)
	defer C.free(unsafe.Pointer(fn))
	if C.sandbox_has(fn) == 0 {
		return missing()
	}
	return nil
}

func missing() error { return errors.New("sandbox: this macOS has no " + initName) }

// Enter confines this process for good. Children inherit the sandbox and
// cannot leave it. On error the caller must not go on to run the job.
func (o Options) Enter() error {
	profile, params, err := o.Profile()
	if err != nil {
		return err
	}
	fn := C.CString(initName)
	defer C.free(unsafe.Pointer(fn))
	text := C.CString(profile)
	defer C.free(unsafe.Pointer(text))
	n := 2*len(params) + 1
	list := unsafe.Slice((**C.char)(C.calloc(C.size_t(n), C.size_t(unsafe.Sizeof(uintptr(0))))), n)
	i := 0
	for name, value := range params {
		list[i], list[i+1] = C.CString(name), C.CString(value)
		i += 2
	}
	var why *C.char
	switch C.sandbox_enter(fn, text, &list[0], &why) {
	case 0:
		return nil
	case -2:
		return missing()
	}
	if why == nil {
		return errors.New("sandbox: " + initName + " failed")
	}
	defer C.sandbox_free(why)
	return errors.New("sandbox: " + C.GoString(why))
}
