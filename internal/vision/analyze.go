package vision

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"math"
	"os/exec"
	"sort"
	"strings"

	"clipvault/internal/vision/detect"
)

// The models come from OpenCV's own collection, https://github.com/opencv/opencv_zoo.
// `make models` fetches them.
var (
	//go:embed models/yolox.onnx
	yolox []byte
	//go:embed models/yunet.onnx
	yunet []byte
)

var wanted = map[int]struct { // COCO classes
	kind  Kind
	label string
}{
	0: {Person, "person"}, 1: {Vehicle, "bicycle"}, 2: {Vehicle, "car"}, 3: {Vehicle, "motorcycle"},
	5: {Vehicle, "bus"}, 7: {Vehicle, "truck"}, 15: {Animal, "cat"}, 16: {Animal, "dog"},
}

// Analyze watches the clip at fps frames per second. ffmpeg is the program that reads the video.
func Analyze(ctx context.Context, ffmpeg, path string, fps float64, threads int) (Result, error) {
	objects, err := detect.Load(yolox, threads)
	if err != nil {
		return Result{}, err
	}
	faces, err := detect.Load(yunet, threads)
	if err != nil {
		return Result{}, err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-loglevel", "error", "-i", path, "-map", "0:v:0",
		"-vf", fmt.Sprintf("fps=%g,scale=w='min(1280,iw)':h=-2", fps), "-c:v", "ppm", "-f", "image2pipe", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return Result{}, err
	}
	a := analyzer{objects: objects, faces: faces}
	r := bufio.NewReaderSize(out, 1<<20)
	n := 0
	for ; ; n++ {
		img, err := readPPM(r)
		if err == io.EOF {
			break
		}
		if err == nil {
			err = a.frame(float64(n)/fps, img)
		}
		if err != nil {
			cancel()
			_ = cmd.Wait()
			return Result{}, err
		}
	}
	if err := cmd.Wait(); err != nil && n == 0 {
		return Result{}, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	if n == 0 {
		return Result{}, errors.New("no pictures in the clip")
	}
	res := a.tracks.finish()
	res.Tracks = append(res.Tracks, a.motion.tracks(res.Tracks)...)
	sort.SliceStable(res.Tracks, func(i, j int) bool { return res.Tracks[i].Points[0][0] < res.Tracks[j].Points[0][0] })
	return res, nil
}

type analyzer struct {
	objects, faces *detect.Net
	tracks         tracker
	motion         motion
	small          []int // the last examined picture, much reduced
	dets           []*detection
}

func (a *analyzer) frame(t float64, img detect.Image) error {
	a.motion.add(t, img)
	small := reduce(img)
	if a.small != nil && !changed(a.small, small) {
		// Nothing moved: whatever was there still is.
		same := make([]*detection, len(a.dets))
		for i, d := range a.dets {
			c := *d
			c.track = nil
			same[i] = &c
		}
		a.tracks.update(t, same)
		return nil
	}
	a.small = small

	scale := math.Min(float64(detect.Side)/float64(img.W), float64(detect.Side)/float64(img.H))
	in := detect.NewImage(detect.Side, detect.Side, 114)
	if err := in.Paste(img, 0, 0, img.W, img.H, 0, 0, int(float64(img.W)*scale), int(float64(img.H)*scale)); err != nil {
		return err
	}
	found, err := a.objects.Objects(in, 0.25)
	if err != nil {
		return err
	}
	W, H := float64(img.W), float64(img.H)
	a.dets = nil
	var people []*detection
	for _, b := range found {
		w, ok := wanted[b.Label]
		if !ok {
			continue
		}
		d := &detection{box: clamp(b.X/scale/W, b.Y/scale/H, b.W/scale/W, b.H/scale/H), kind: w.kind, label: w.label, score: b.Score}
		if d.w <= 0 || d.h <= 0 {
			continue
		}
		a.dets = append(a.dets, d)
		if w.kind == Person {
			people = append(people, d)
		}
	}

	seen, err := a.findFaces(img, people)
	if err != nil {
		return err
	}
	for i := range seen {
		if seen[i].of == nil { // right up against the camera only a face may show
			f := seen[i].box
			d := &detection{box: clamp(f.x-f.w*0.7, f.y-f.h*0.4, f.w*2.4, f.h*3), kind: Person, label: "person", score: seen[i].score}
			seen[i].of = d
			a.dets = append(a.dets, d)
		}
	}
	a.tracks.update(t, a.dets)
	for _, d := range a.dets {
		// Large and certain is clear. A little better is not worth the work of another picture.
		if k, q := d.track, d.score*math.Sqrt(d.w*d.h); k != nil && q > k.pic*1.1 {
			jpg, err := portrait(img, d.box, 1.15)
			if err != nil {
				return err
			}
			k.pic, k.Picture = q, jpg
		}
	}
	for _, f := range seen {
		if k := f.of.track; k != nil && f.quality > k.face {
			jpg, err := portrait(img, f.box, 1.6)
			if err != nil {
				return err
			}
			k.face, k.Track.Face, k.FaceAt = f.quality, jpg, t
		}
	}
	return nil
}

type face struct {
	box
	score, quality float64
	of             *detection
}

// findFaces looks closely at the head end of each person, four to a picture, so that faces too
// small to find in the whole frame are enlarged first. With nobody in view it checks the frame.
func (a *analyzer) findFaces(img detect.Image, people []*detection) ([]face, error) {
	type cell struct {
		x, y, w, h int
		of         *detection
	}
	W, H := float64(img.W), float64(img.H)
	var cells []cell
	for _, p := range people {
		b := clamp(p.x-p.w*0.15, p.y-p.h*0.08, p.w*1.3, p.h*0.55)
		c := cell{int(b.x * W), int(b.y * H), int(b.w * W), int(b.h * H), p}
		if c.w >= 24 && c.h >= 24 {
			cells = append(cells, c)
		}
	}
	grid := 2
	if len(people) == 0 {
		cells, grid = []cell{{0, 0, img.W, img.H, nil}}, 1
	}
	side := detect.Side / grid
	var out []face
	for len(cells) > 0 {
		now := cells[:min(len(cells), grid*grid)]
		cells = cells[len(now):]
		in := detect.NewImage(detect.Side, detect.Side, 0)
		scales := make([]float64, len(now))
		for i, c := range now {
			s := math.Min(math.Min(float64(side)/float64(c.w), float64(side)/float64(c.h)), 4)
			scales[i] = s
			if err := in.Paste(img, c.x, c.y, c.w, c.h, i%grid*side, i/grid*side, max(1, int(float64(c.w)*s)), max(1, int(float64(c.h)*s))); err != nil {
				return nil, err
			}
		}
		found, err := a.faces.Faces(in, 0.7)
		if err != nil {
			return nil, err
		}
		best := map[*detection]int{}
		for _, b := range found {
			i := int(b.X+b.W/2)/side + int(b.Y+b.H/2)/side*grid
			if b.X+b.W/2 < 0 || b.Y+b.H/2 < 0 || i >= len(now) {
				continue
			}
			c, s := now[i], scales[i]
			px := func(v float64) float64 { return (v-float64(i%grid*side))/s + float64(c.x) }
			py := func(v float64) float64 { return (v-float64(i/grid*side))/s + float64(c.y) }
			size := b.W / s
			if size < 14 {
				continue // too few pixels to be worth showing
			}
			// Prefer large faces looking at the camera: the nose sits midway between the eyes.
			eyes := math.Abs(b.Points[2] - b.Points[0])
			side := math.Abs(b.Points[4]-(b.Points[0]+b.Points[2])/2) / math.Max(eyes, 1)
			f := face{box: clamp(px(b.X)/W, py(b.Y)/H, b.W/s/W, b.H/s/H), score: b.Score, of: c.of,
				quality: b.Score * math.Min(size, 160) / 160 * (0.3 + 0.7*math.Max(0, 1-side))}
			if j, ok := best[c.of]; ok && c.of != nil { // one face per person
				if out[j].quality < f.quality {
					out[j] = f
				}
				continue
			}
			best[c.of] = len(out)
			out = append(out, f)
		}
	}
	return out, nil
}

// portrait cuts the face out with some room around it.
func portrait(img detect.Image, b box, room float64) ([]byte, error) {
	W, H := float64(img.W), float64(img.H)
	side := int(math.Min(math.Max(b.w*W, b.h*H)*room, math.Min(W, H)))
	x := min(max(int(b.cx()*W)-side/2, 0), img.W-side)
	y := min(max(int(b.cy()*H)-side/2, 0), img.H-side)
	n := min(max(side, 96), 256)
	cut := detect.NewImage(n, n, 0)
	if err := cut.Paste(img, x, y, side, side, 0, 0, n, n); err != nil {
		return nil, err
	}
	rgba := image.NewRGBA(image.Rect(0, 0, n, n))
	for i, j := 0, 0; i < len(cut.Pix); i, j = i+3, j+4 {
		rgba.Pix[j], rgba.Pix[j+1], rgba.Pix[j+2], rgba.Pix[j+3] = cut.Pix[i+2], cut.Pix[i+1], cut.Pix[i], 255
	}
	var buf bytes.Buffer
	err := jpeg.Encode(&buf, rgba, &jpeg.Options{Quality: 88})
	return buf.Bytes(), err
}

func clamp(x, y, w, h float64) box {
	x2, y2 := math.Min(x+w, 1), math.Min(y+h, 1)
	x, y = math.Max(x, 0), math.Max(y, 0)
	return box{x, y, x2 - x, y2 - y}
}

const cols, rows = 48, 32

// reduce averages the picture's brightness over a coarse grid.
func reduce(img detect.Image) []int { return average(img, cols, rows, 3) }

// average looks at every step-th pixel each way.
func average(img detect.Image, cols, rows, step int) []int {
	sum, n := make([]int, cols*rows), make([]int, cols*rows)
	for y := 0; y < img.H; y += step {
		for x := 0; x < img.W; x += step {
			p := (y*img.W + x) * 3
			c := y*rows/img.H*cols + x*cols/img.W
			sum[c] += int(img.Pix[p]) + 2*int(img.Pix[p+1]) + int(img.Pix[p+2])
			n[c]++
		}
	}
	for i := range sum {
		sum[i] /= max(n[i], 1) // 0 to 1020
	}
	return sum
}

func changed(a, b []int) bool {
	for i := range a {
		if d := a[i] - b[i]; d > 14 || d < -14 {
			return true
		}
	}
	return false
}

// readPPM reads one picture of ffmpeg's output and turns it into BGR.
func readPPM(r *bufio.Reader) (detect.Image, error) {
	var w, h, top int
	if _, err := r.Peek(1); err != nil {
		return detect.Image{}, err
	}
	if _, err := fmt.Fscanf(r, "P6\n%d %d\n%d\n", &w, &h, &top); err != nil || top != 255 || w < 16 || h < 16 || w > 8192 || h > 8192 {
		return detect.Image{}, fmt.Errorf("unreadable picture from ffmpeg (%v)", err)
	}
	img := detect.Image{W: w, H: h, Pix: make([]byte, w*h*3)}
	if _, err := io.ReadFull(r, img.Pix); err != nil {
		return detect.Image{}, io.EOF // cut short
	}
	for i := 0; i < len(img.Pix); i += 3 {
		img.Pix[i], img.Pix[i+2] = img.Pix[i+2], img.Pix[i]
	}
	return img, nil
}
