BINARY := bin/jtao
COMMIT := $(shell git rev-parse HEAD 2>/dev/null || echo unknown)

.PHONY: build test test-race clean install ui-embed desktop-dev desktop-build desktop-install plugin-reinstall agy-plugin-install

ui-embed:
	cd desktop && pnpm run build:embed

desktop-dev: install
	cd desktop && pnpm tauri dev

desktop-build: ui-embed install
	cd desktop && pnpm tauri build --bundles app

desktop-install: desktop-build
	rm -rf /Applications/jtao.app
	ditto desktop/src-tauri/target/release/bundle/macos/jtao.app /Applications/jtao.app
	/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -u "$$(pwd)/desktop/src-tauri/target/release/bundle/macos/jtao.app" || true
	rm -rf desktop/src-tauri/target/release/bundle/macos/jtao.app
	/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -f /Applications/jtao.app || true

build:
	CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w -X github.com/JacobZyy/jtao/internal/cli.Commit=$(COMMIT)" -o $(BINARY) ./cmd/jtao

test:
	go test ./...

test-race:
	go test -race ./...

install: build
	mkdir -p $${HOME}/.local/bin
	rm -f $${HOME}/.local/bin/jtao
	cp $(BINARY) $${HOME}/.local/bin/jtao

plugin-reinstall: install
	codex plugin remove jtao@jtao || true
	codex plugin add jtao@jtao

agy-plugin-install: install
	mkdir -p $${HOME}/.gemini/config/plugins
	rm -rf $${HOME}/.gemini/config/plugins/jtao
	cp -R plugins/agy-jtao $${HOME}/.gemini/config/plugins/jtao
	chmod +x $${HOME}/.gemini/config/plugins/jtao/bin/jtao-launch.sh

clean:
	rm -rf bin/
