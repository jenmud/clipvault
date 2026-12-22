//go:build !amd64

package nn

const fast = false

func kernelAVX2(k int, a, b, c *float32, stride int) { panic("unreachable") }
func sigmoidAVX2(dst, src *float32, n, times int)    { panic("unreachable") }
