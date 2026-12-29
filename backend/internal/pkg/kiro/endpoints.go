package kiro

import "fmt"

// defaultRegion 是账号未指定 region 时的默认值。
const defaultRegion = "us-east-1"

// Endpoint 是一个可用的上游转发目标。
type Endpoint struct {
	// URL 是完整请求地址。
	URL string
	// Origin 填进 userInputMessage.origin。
	Origin string
	// Name 用于日志与监控。
	Name string
}

// RustIDEEndpointFor returns the single Kiro IDE endpoint used by kiro.rs.
// The Rust implementation does not switch between legacy CodeWhisperer,
// Amazon Q, or CLI runtime endpoint families.
func RustIDEEndpointFor(region string) Endpoint {
	if region == "" {
		region = defaultRegion
	}
	return Endpoint{
		URL:    fmt.Sprintf("https://q.%s.amazonaws.com/generateAssistantResponse", region),
		Origin: "AI_EDITOR",
		Name:   "Kiro IDE (kiro.rs)",
	}
}

// RustEndpointsFor returns the single production endpoint migrated from
// kiro.rs. API-key and OAuth accounts use the same IDE endpoint. API-key
// authentication is expressed by the tokentype header, matching the Rust
// implementation.
func RustEndpointsFor(_ bool, region string) []Endpoint {
	return []Endpoint{RustIDEEndpointFor(region)}
}
