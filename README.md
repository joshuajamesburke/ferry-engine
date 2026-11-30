# Ferry engine

The engine inside [Ferry](https://github.com/joshuajamesburke/android-messenger/releases/latest),
a Mac app for Google Messages on an Android phone. It's the helper program at
`Ferry.app/Contents/Helpers/engine`: it keeps the connection to Google
Messages and a local database of your conversations, and the app talks to it
over a pipe.

It's built on [libgm](https://github.com/mautrix/gmessages/tree/main/pkg/libgm),
the Google Messages client library from the mautrix-gmessages project. Like
libgm, the engine is free software under the
[GNU Affero General Public License v3](LICENSE).

Each Ferry release has a tag here with the engine source it ships, like
`v0.4.0`.

## The protocol

The app starts the engine and sends it one JSON object per line on stdin; the
engine answers and sends events on stdout. Nothing listens on a network port.
[PROTOCOL.md](PROTOCOL.md) describes every request and event.

## Building

You need Go 1.27 or later. Ferry builds the engine like this, once per chip,
and combines the two with `lipo`:

```bash
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath \
  -ldflags "-X 'main.Version=0.4.0 (4)'" -o engine ./cmd/engine
```

`go test ./...` runs the tests.

To use your build, put it at `Ferry.app/Contents/Helpers/engine` and re-sign
the app (`codesign --force --deep --sign - Ferry.app`).
