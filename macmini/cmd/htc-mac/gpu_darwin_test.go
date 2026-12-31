package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// metal makes a device, compiles a kernel at run time and checks what it computes.
const metal = `#import <Metal/Metal.h>
#include <stdio.h>
int main(void) { @autoreleasepool {
	id<MTLDevice> d = MTLCreateSystemDefaultDevice();
	if (!d) { puts("no device"); return 1; }
	NSError *e = nil;
	id<MTLLibrary> lib = [d newLibraryWithSource:@"kernel void k(device float *a [[buffer(0)]], uint i [[thread_position_in_grid]]) { a[i] = a[i] * 2.0 + 1.0; }" options:nil error:&e];
	if (!lib) { puts("no compiler"); return 2; }
	id<MTLComputePipelineState> ps = [d newComputePipelineStateWithFunction:[lib newFunctionWithName:@"k"] error:&e];
	if (!ps) { puts("no pipeline"); return 3; }
	int n = 1 << 20;
	id<MTLBuffer> b = [d newBufferWithLength:n * sizeof(float) options:MTLResourceStorageModeShared];
	float *a = b.contents;
	for (int i = 0; i < n; i++) a[i] = i;
	id<MTLCommandBuffer> cb = [[d newCommandQueue] commandBuffer];
	id<MTLComputeCommandEncoder> en = [cb computeCommandEncoder];
	[en setComputePipelineState:ps];
	[en setBuffer:b offset:0 atIndex:0];
	[en dispatchThreads:MTLSizeMake(n, 1, 1) threadsPerThreadgroup:MTLSizeMake(256, 1, 1)];
	[en endEncoding];
	[cb commit];
	[cb waitUntilCompleted];
	for (int i = 0; i < n; i += 4099) if (a[i] != i * 2.0f + 1.0f) { puts("wrong result"); return 4; }
	puts("computed");
	return 0;
}}`

// A job with the GPU computes on it with Metal; a job without it has no GPU.
func TestGPUJobComputes(t *testing.T) {
	// The profile names the GPU of Apple silicon, which a virtual machine does not have.
	if out, _ := exec.Command("ioreg", "-r", "-c", "AGXAccelerator", "-d", "1").Output(); !strings.Contains(string(out), "AGXAccelerator") {
		t.Skip("this Mac has no Apple GPU")
	}
	for _, gpu := range []bool{true, false} {
		b := newBench(t, config{GPU: gpu})
		src, program := filepath.Join(b.job, "metal.m"), filepath.Join(b.job, "metal")
		if err := os.WriteFile(src, []byte(metal), 0o600); err != nil {
			t.Fatal(err)
		}
		command(t, "clang", "-fobjc-arc", "-o", program, src, "-framework", "Metal", "-framework", "Foundation")
		out, err := b.run(nil, program)
		if gpu && (err != nil || !strings.Contains(out, "computed")) {
			t.Error("a job with the GPU cannot use it:", err, out)
		}
		if !gpu && (err == nil || !strings.Contains(out, "no device")) {
			t.Error("a job without the GPU has one:", err, out)
		}
	}
}
