package kiro

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// HeaderOptions contains the inputs needed to construct a kiro.rs IDE request.
type HeaderOptions struct {
	Endpoint    Endpoint
	BearerToken string
	MachineID   string
	IsAPIKey    bool
	Profile     ClientProfile
}

// RustCompatProfile returns the kiro.rs-compatible client identity.
func RustCompatProfile() ClientProfile {
	return rustCompatProfileOnce()
}

const (
	rustCompatSDKVersion   = "1.0.34"
	rustCompatRuntimeSDK   = "1.0.0"
	rustCompatRuntimeAPI   = "codewhispererruntime"
	rustCompatStreamingAPI = "codewhispererstreaming"
)

// BuildRustCompatAPIHeaders constructs the headers used by kiro.rs' IDE
// endpoint. The same shape is used for OAuth and API-key credentials. API-key
// accounts differ only by the tokentype header, matching kiro.rs.
func BuildRustCompatAPIHeaders(opts HeaderOptions) http.Header {
	p := opts.Profile
	if strings.TrimSpace(p.KiroVersion) == "" {
		p = RustCompatProfile()
	}
	kiroVersion := strings.TrimSpace(p.KiroVersion)
	if kiroVersion == "" {
		kiroVersion = RustCompatProfile().KiroVersion
	}
	systemVersion := strings.TrimSpace(p.SystemVersion)
	if systemVersion == "" {
		systemVersion = RustCompatProfile().SystemVersion
	}
	nodeVersion := strings.TrimSpace(p.NodeVersion)
	if nodeVersion == "" {
		nodeVersion = RustCompatProfile().NodeVersion
	}
	host := endpointHost(opts.Endpoint.URL)
	machineID := strings.TrimSpace(opts.MachineID)
	tag := "KiroIDE-" + kiroVersion
	if machineID != "" {
		tag += "-" + machineID
	}

	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set("User-Agent", "aws-sdk-js/"+rustCompatSDKVersion+" ua/2.1 os/"+systemVersion+" lang/js md/nodejs#"+nodeVersion+" api/"+rustCompatStreamingAPI+"#"+rustCompatSDKVersion+" m/E "+tag)
	h.Set("x-amz-user-agent", "aws-sdk-js/"+rustCompatSDKVersion+" "+tag)
	h.Set("x-amzn-codewhisperer-optout", "true")
	h.Set("x-amzn-kiro-agent-mode", "vibe")
	if host != "" {
		h.Set("Host", host)
	}
	h.Set("amz-sdk-invocation-id", uuid.NewString())
	h.Set("amz-sdk-request", "attempt=1; max=3")
	if token := strings.TrimSpace(opts.BearerToken); token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if opts.IsAPIKey {
		h.Set("tokentype", "API_KEY")
	}
	return h
}

// BuildRustCompatUsageHeaders constructs the getUsageLimits headers from
// kiro.rs' token_manager implementation. It intentionally uses the runtime
// SDK identity, independently of the streaming request identity.
func BuildRustCompatUsageHeaders(endpointURL, bearerToken, machineID string, isAPIKey bool, profile ClientProfile) http.Header {
	p := profile
	if strings.TrimSpace(p.KiroVersion) == "" {
		p = RustCompatProfile()
	}
	kiroVersion := strings.TrimSpace(p.KiroVersion)
	if kiroVersion == "" {
		kiroVersion = RustCompatProfile().KiroVersion
	}
	systemVersion := strings.TrimSpace(p.SystemVersion)
	if systemVersion == "" {
		systemVersion = RustCompatProfile().SystemVersion
	}
	nodeVersion := strings.TrimSpace(p.NodeVersion)
	if nodeVersion == "" {
		nodeVersion = RustCompatProfile().NodeVersion
	}
	tag := "KiroIDE-" + kiroVersion
	if machineID = strings.TrimSpace(machineID); machineID != "" {
		tag += "-" + machineID
	}

	h := make(http.Header)
	h.Set("x-amz-user-agent", "aws-sdk-js/"+rustCompatRuntimeSDK+" "+tag)
	h.Set("User-Agent", "aws-sdk-js/"+rustCompatRuntimeSDK+" ua/2.1 os/"+systemVersion+" lang/js md/nodejs#"+nodeVersion+" api/"+rustCompatRuntimeAPI+"#"+rustCompatRuntimeSDK+" m/N,E "+tag)
	if host := endpointHost(endpointURL); host != "" {
		h.Set("Host", host)
	}
	h.Set("amz-sdk-invocation-id", uuid.NewString())
	h.Set("amz-sdk-request", "attempt=1; max=1")
	if token := strings.TrimSpace(bearerToken); token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if isAPIKey {
		h.Set("tokentype", "API_KEY")
	}
	return h
}

func endpointHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}
