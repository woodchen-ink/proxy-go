package service

import (
	"net/http"
	"testing"
)

func TestApplySVGSandbox(t *testing.T) {
	cases := []struct {
		contentType string
		upstreamCSP string
		want        string
	}{
		{"image/svg+xml", "", svgSandboxCSP},
		{"Image/SVG+XML; charset=utf-8", "", svgSandboxCSP},
		{"image/svg+xml", "default-src *", svgSandboxCSP}, // 上游宽松的 CSP 被覆盖
		{"image/png", "", ""},
		{"text/html", "default-src 'self'", "default-src 'self'"}, // 非 SVG 不动
		{"", "", ""},
	}
	for _, c := range cases {
		h := http.Header{}
		if c.contentType != "" {
			h.Set("Content-Type", c.contentType)
		}
		if c.upstreamCSP != "" {
			h.Set("Content-Security-Policy", c.upstreamCSP)
		}
		ApplySVGSandbox(h)
		if got := h.Get("Content-Security-Policy"); got != c.want {
			t.Errorf("Content-Type %q: CSP = %q, want %q", c.contentType, got, c.want)
		}
	}
}

// 回源响应: 上游 CSP 被剥掉后, SVG 仍要带上沙箱 CSP
func TestProcessResponseSVGSandbox(t *testing.T) {
	dst := http.Header{}
	src := http.Header{"Content-Type": {"image/svg+xml"}, "Content-Security-Policy": {"default-src *"}}
	copyFilteredHeaders(dst, src, securityHeadersToStrip)
	ApplySVGSandbox(dst)
	if got := dst.Get("Content-Security-Policy"); got != svgSandboxCSP {
		t.Fatalf("CSP = %q, want %q", got, svgSandboxCSP)
	}
}
