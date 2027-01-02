package magpie

import "runtime"

// OS build tags alone also match Android (linux) and iOS (darwin). Keep
// the launch boundary independent of native plugin / CGO availability.
const bunPlatformSupported = (runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows") &&
	(runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")
