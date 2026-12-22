BIN := bin
IMAGE := clipvault

MODELS := internal/vision/models
ZOO := https://media.githubusercontent.com/media/opencv/opencv_zoo/main/models

# ffmpeg is packed into the program. These are LGPL builds listed on ffmpeg.org; the version is
# fixed and checked. To pack one of your own instead: make FFMPEG=/path/to/ffmpeg
ARCH := $(shell go env GOOS)-$(shell go env GOARCH)
FF := https://github.com/BtbN/FFmpeg-Builds/releases/download/autobuild-2026-11-30-12-45/ffmpeg-n8.1.3-1018-g945159fc5b
FF_linux-amd64 := linux64 254dbd9798cfd2248168239121a3385f06c6d41919051ebe11a5317c2ac2af5e
FF_linux-arm64 := linuxarm64 7bb6b61d7b6883f65ad77a674872e2884cbac6de4537bea9d7c99c99642c207c
PACK := internal/ffmpeg/ffmpeg.gz

.PHONY: all deps generate models build slim pack docker run dev test clean

all: generate build

## deps: install templ and the Tailwind CLI (npm), and fill in go.sum
deps:
	go install github.com/a-h/templ/cmd/templ@v0.3.977
	npm install
	go mod tidy

## generate: compile .templ files and the Tailwind stylesheet
generate:
	templ generate
	npx tailwindcss -i web/input.css -o internal/web/assets/css/app.css --minify

## models: download the detection models (36 MB) and check them
models: $(MODELS)/yolox.onnx $(MODELS)/yunet.onnx

$(MODELS)/yolox.onnx:
	mkdir -p $(MODELS)
	curl -fsSL -o $@.tmp $(ZOO)/object_detection_yolox/object_detection_yolox_2022nov.onnx
	echo "c5c2d13e59ae883e6af3b45daea64af4833a4951c92d116ec270d9ddbe998063  $@.tmp" | sha256sum -c -
	mv $@.tmp $@

$(MODELS)/yunet.onnx:
	mkdir -p $(MODELS)
	curl -fsSL -o $@.tmp $(ZOO)/face_detection_yunet/face_detection_yunet_2023mar.onnx
	echo "8f2383e4dd3cfbb4553ea8718107fc0423210dc964f9f4280604804ed2552fa4  $@.tmp" | sha256sum -c -
	mv $@.tmp $@

## pack: put ffmpeg where the build embeds it
pack:
ifdef FFMPEG
	gzip -9 -n -c "$(FFMPEG)" > $(PACK).tmp
	mv $(PACK).tmp $(PACK)
else
	@test -n "$(FF_$(ARCH))" || { echo "No packaged ffmpeg for $(ARCH): use make FFMPEG=/path/to/ffmpeg, or make slim"; exit 1; }
	@test -s $(PACK) || $(MAKE) --no-print-directory fetch-ffmpeg NAME=$(word 1,$(FF_$(ARCH))) SUM=$(word 2,$(FF_$(ARCH)))
endif

fetch-ffmpeg:
	curl -fsSL -o $(PACK).tar.xz $(FF)-$(NAME)-lgpl-8.1.tar.xz
	echo "$(SUM)  $(PACK).tar.xz" | sha256sum -c -
	tar -xJOf $(PACK).tar.xz --wildcards '*/bin/ffmpeg' | gzip -9 -n > $(PACK).tmp
	mv $(PACK).tmp $(PACK)
	rm $(PACK).tar.xz

## build: one program with everything inside: page, models and ffmpeg
build: models pack
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -tags bundle -o $(BIN)/clipvault ./cmd/clipvault

## slim: the same without ffmpeg, which must then be installed on the machine
slim: generate models
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BIN)/clipvault ./cmd/clipvault

## docker: build the image that docker-compose.yml runs. It stays on this machine.
docker: generate
	docker build -t $(IMAGE) .

run: all
	./$(BIN)/clipvault

## dev: rebuild templ + CSS on save (run `go run ./cmd/clipvault` in another terminal)
dev:
	templ generate --watch & npx tailwindcss -i web/input.css -o internal/web/assets/css/app.css --watch

test: models
	go test ./...

clean:
	rm -rf $(BIN)
