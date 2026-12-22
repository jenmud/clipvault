package nn

import "golang.org/x/sys/cpu"

// fast is set on processors with AVX2 and FMA: Intel since 2013, AMD since 2015.
var fast = cpu.X86.HasAVX2 && cpu.X86.HasFMA

//go:noescape
func kernelAVX2(k int, a, b, c *float32, stride int)

//go:noescape
func sigmoidAVX2(dst, src *float32, n, times int)
