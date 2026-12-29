package kiro

import (
	"os"
	"strings"
	"sync"
)

// ClientProfile 是伪装成 Kiro IDE 所需的版本信息。
type ClientProfile struct {
	KiroVersion   string
	NodeVersion   string
	SystemVersion string
}

// 环境变量可在不重新构建的情况下覆盖客户端身份，进程启动后首次使用时读取一次。
const (
	envKiroVersion       = "KIRO_CLIENT_VERSION"
	envKiroNodeVersion   = "KIRO_CLIENT_NODE_VERSION"
	envKiroSystemVersion = "KIRO_CLIENT_SYSTEM_VERSION"
)

var rustCompatProfileOnce = sync.OnceValue(func() ClientProfile {
	return applyProfileOverrides(ClientProfile{
		KiroVersion:   "1.4.178",
		NodeVersion:   "22.22.0",
		SystemVersion: "darwin#24.6.0",
	}, os.Getenv)
})

func applyProfileOverrides(p ClientProfile, getenv func(string) string) ClientProfile {
	set := func(dst *string, key string) {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			*dst = v
		}
	}
	set(&p.KiroVersion, envKiroVersion)
	set(&p.NodeVersion, envKiroNodeVersion)
	set(&p.SystemVersion, envKiroSystemVersion)
	return p
}
