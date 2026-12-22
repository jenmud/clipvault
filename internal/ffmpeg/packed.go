//go:build bundle

package ffmpeg

import _ "embed"

//go:embed ffmpeg.gz
var packed []byte
