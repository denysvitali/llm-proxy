package zcode

import (
	"net/http"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// zcodeOSVersion mirrors Node's os.release(), which the open-source client
// sends as X-Os-Version. It is detected once so all requests from one proxy
// process present the same host identity.
var zcodeOSVersion = detectZCodeOSVersion()

func detectZCodeOSVersion() string {
	if runtime.GOOS == "windows" {
		return runtime.GOOS
	}
	output, err := exec.Command("uname", "-r").Output()
	if err == nil {
		if version := strings.TrimSpace(string(output)); version != "" {
			return version
		}
	}
	return runtime.GOOS
}

func zcodeOSCategory() string {
	switch runtime.GOOS {
	case "darwin":
		return "macos"
	case "windows":
		return "windows"
	default:
		return "linux"
	}
}

func zcodeArch() string {
	if runtime.GOARCH == "amd64" {
		return "x64"
	}
	return runtime.GOARCH
}

func zcodeClientTimezone() string {
	name := time.Now().Location().String()
	if name == "" || name == "Local" {
		return "UTC"
	}
	return name
}

// setClientHeaders applies the identity headers the open-source ZCode desktop
// client sends on every plan-gateway request (model, billing, and claim).
func setClientHeaders(h http.Header) {
	h.Set("User-Agent", "ZCode/"+zcodeAppVersion)
	h.Set("X-ZCode-App-Version", zcodeAppVersion)
	h.Set("X-Title", "Z Code@electron")
	h.Set("HTTP-Referer", "https://zcode.z.ai")
	h.Set("X-Platform", runtime.GOOS+"-"+zcodeArch())
	h.Set("X-Release-Channel", "production")
	h.Set("X-Client-Language", zcodeLanguage)
	h.Set("X-Client-Timezone", zcodeClientTimezone())
	h.Set("X-Os-Category", zcodeOSCategory())
	// The client reports the host OS release (Node's os.release()).
	h.Set("X-Os-Version", zcodeOSVersion)
}
