package provider

import (
	"fmt"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// NormalizeOrigin validates a provider Base URL and returns:
//   - canonicalBaseURL: cleaned http(s) URL without trailing slash, userinfo, query, or fragment
//   - origin: canonical "scheme://host:effective_port" identity used for credential isolation
//
// Rejects non-http(s) schemes, embedded userinfo credentials, missing/malformed hosts,
// invalid ports, query/fragment components, and cloud metadata addresses.
func NormalizeOrigin(rawURL string) (canonicalBaseURL string, origin string, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", "", fmt.Errorf("provider base URL is required")
	}
	if strings.ContainsAny(trimmed, " \t\r\n") {
		return "", "", fmt.Errorf("provider base URL must not contain whitespace")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("invalid provider base URL: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("unsupported provider base URL scheme %q (only http and https are allowed)", u.Scheme)
	}
	if u.User != nil {
		return "", "", fmt.Errorf("provider base URL must not contain embedded userinfo credentials")
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", "", fmt.Errorf("provider base URL must not contain query parameters or fragments")
	}

	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" {
		return "", "", fmt.Errorf("provider base URL host is required")
	}
	if isUnsafeProviderHost(host) {
		return "", "", fmt.Errorf("provider base URL host %q is not allowed", host)
	}

	port := strings.TrimSpace(u.Port())
	if port != "" {
		pNum, perr := strconv.Atoi(port)
		if perr != nil || pNum < 1 || pNum > 65535 {
			return "", "", fmt.Errorf("provider base URL has invalid port %q", port)
		}
	}
	effectivePort := port
	if effectivePort == "" {
		if scheme == "https" {
			effectivePort = "443"
		} else {
			effectivePort = "80"
		}
	}

	formattedHost := host
	if strings.Contains(host, ":") {
		formattedHost = "[" + host + "]"
	}
	origin = fmt.Sprintf("%s://%s:%s", scheme, formattedHost, effectivePort)

	cleanPath := strings.TrimRight(u.EscapedPath(), "/")
	uHost := formattedHost
	if port != "" && !((scheme == "https" && port == "443") || (scheme == "http" && port == "80")) {
		uHost = formattedHost + ":" + port
	}
	canonicalBaseURL = fmt.Sprintf("%s://%s%s", scheme, uHost, cleanPath)
	return canonicalBaseURL, origin, nil
}

// IsOpenAIEndpoint reports whether the provider name or base URL refers to OpenAI's API.
// Local/custom OpenAI-compatible proxies with generic provider name "openai-compatible"
// return false so OpenAI-only reasoning parameters are never sent to them.
func IsOpenAIEndpoint(providerName, baseURL string) bool {
	name := strings.ToLower(strings.TrimSpace(providerName))
	if name == "openai" || name == "openai-responses" || name == "openai-chat" {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	return host == "api.openai.com" || strings.HasSuffix(host, ".openai.com")
}

func isUnsafeProviderHost(host string) bool {
	if host == "metadata" || host == "metadata.google.internal" || host == "metadata.goog" {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		if addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() {
			return true
		}
		metaPrefix := netip.MustParsePrefix("169.254.0.0/16")
		if metaPrefix.Contains(addr) {
			return true
		}
	}
	return false
}
