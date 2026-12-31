package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mps multiplies matrices with Metal Performance Shaders and with MPSGraph, which PyTorch's mps device uses.
const mps = `#import <Metal/Metal.h>
#import <MetalPerformanceShaders/MetalPerformanceShaders.h>
#import <MetalPerformanceShadersGraph/MetalPerformanceShadersGraph.h>
#include <stdio.h>
int main(void) { @autoreleasepool {
	id<MTLDevice> d = MTLCreateSystemDefaultDevice();
	if (!d) { puts("no device"); return 1; }
	if (!MPSSupportsMTLDevice(d)) { puts("no mps"); return 2; }
	const int n = 256;
	NSUInteger bytes = n * n * sizeof(float);
	id<MTLBuffer> a = [d newBufferWithLength:bytes options:MTLResourceStorageModeShared];
	id<MTLBuffer> b = [d newBufferWithLength:bytes options:MTLResourceStorageModeShared];
	id<MTLBuffer> c = [d newBufferWithLength:bytes options:MTLResourceStorageModeShared];
	float *pa = a.contents, *pb = b.contents, *pc = c.contents;
	for (int i = 0; i < n * n; i++) { pa[i] = 1; pb[i] = 2; }
	MPSMatrixDescriptor *desc = [MPSMatrixDescriptor matrixDescriptorWithRows:n columns:n rowBytes:n * sizeof(float) dataType:MPSDataTypeFloat32];
	MPSMatrixMultiplication *mm = [[MPSMatrixMultiplication alloc] initWithDevice:d transposeLeft:NO transposeRight:NO resultRows:n resultColumns:n interiorColumns:n alpha:1 beta:0];
	id<MTLCommandBuffer> cb = [[d newCommandQueue] commandBuffer];
	[mm encodeToCommandBuffer:cb
		leftMatrix:[[MPSMatrix alloc] initWithBuffer:a descriptor:desc]
		rightMatrix:[[MPSMatrix alloc] initWithBuffer:b descriptor:desc]
		resultMatrix:[[MPSMatrix alloc] initWithBuffer:c descriptor:desc]];
	[cb commit];
	[cb waitUntilCompleted];
	if (cb.error) { printf("mps failed: %s\n", cb.error.localizedDescription.UTF8String); return 3; }
	for (int i = 0; i < n * n; i += 997) if (pc[i] != 2.0f * n) { puts("mps wrong result"); return 4; }

	MPSGraph *g = [MPSGraph new];
	MPSGraphTensor *x = [g placeholderWithShape:@[@64, @64] dataType:MPSDataTypeFloat32 name:nil];
	MPSGraphTensor *y = [g matrixMultiplicationWithPrimaryTensor:x secondaryTensor:x name:nil];
	MPSGraphTensor *z = [g reductionSumWithTensor:y axes:@[@0, @1] name:nil];
	static float in[64 * 64];
	for (int i = 0; i < 64 * 64; i++) in[i] = 1;
	MPSGraphTensorData *feed = [[MPSGraphTensorData alloc] initWithDevice:[MPSGraphDevice deviceWithMTLDevice:d]
		data:[NSData dataWithBytes:in length:sizeof in] shape:@[@64, @64] dataType:MPSDataTypeFloat32];
	NSDictionary *res = [g runWithFeeds:@{x: feed} targetTensors:@[z] targetOperations:nil];
	float sum = 0;
	[[res[z] mpsndarray] readBytes:&sum strideBytes:nil];
	if (sum != 64.0f * 64 * 64) { printf("graph wrong result %f\n", sum); return 5; }
	puts("computed");
	return 0;
}}`

// A job with the GPU computes with Metal Performance Shaders and MPSGraph.
func TestGPUJobUsesMPS(t *testing.T) {
	if out, _ := exec.Command("ioreg", "-r", "-c", "AGXAccelerator", "-d", "1").Output(); !strings.Contains(string(out), "AGXAccelerator") {
		t.Skip("this Mac has no Apple GPU")
	}
	b := newBench(t, config{GPU: true})
	src, program := filepath.Join(b.job, "mps.m"), filepath.Join(b.job, "mps")
	if err := os.WriteFile(src, []byte(mps), 0o600); err != nil {
		t.Fatal(err)
	}
	command(t, "clang", "-fobjc-arc", "-o", program, src, "-framework", "Metal", "-framework", "Foundation",
		"-framework", "MetalPerformanceShaders", "-framework", "MetalPerformanceShadersGraph")
	if out, err := b.run(nil, program); err != nil || !strings.Contains(out, "computed") {
		t.Error("a job with the GPU cannot use MPS:", err, out)
	}
}

// A job with the GPU runs a model with llama.cpp on Metal. HTC_MAC_TEST_GGUF names a model to run;
// llama.cpp is looked for under the software directory, /opt/homebrew by default.
func TestGPUJobRunsLlamaCpp(t *testing.T) {
	model := os.Getenv("HTC_MAC_TEST_GGUF")
	if model == "" {
		t.Skip("HTC_MAC_TEST_GGUF names no model")
	}
	software := os.Getenv("HTC_MAC_TEST_SOFTWARE")
	if software == "" {
		software = "/opt/homebrew"
	}
	program := filepath.Join(software, "bin", "llama-simple")
	if _, err := os.Stat(program); err != nil {
		t.Skip("no llama.cpp:", err)
	}
	software, err := filepath.EvalSymlinks(software)
	if err != nil {
		t.Fatal(err)
	}
	b := newBench(t, config{GPU: true, Software: software})
	data, err := os.ReadFile(model) //nolint:gosec // the model the person running the tests names
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(b.job, "model.gguf")
	if err := os.WriteFile(copied, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := b.run(nil, program, "-m", copied, "-ngl", "99", "-n", "32", "Once upon a time")
	if err != nil || !strings.Contains(out, "offloaded") || !strings.Contains(out, "MTL") {
		t.Error("a job with the GPU cannot run llama.cpp on it:", err, out)
	}
}
