package netutil

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func TestIsPublicIP(t *testing.T) {
	tests := []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", false},
		{"::1", false},
		{"10.0.0.1", false},
		{"172.16.5.4", false},
		{"192.168.1.10", false},
		{"169.254.169.254", false},
		{"100.64.0.1", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"255.255.255.255", false},
		{"fc00::1", false},
		{"fe80::1", false},
		{"1.1.1.1", true},
		{"8.8.8.8", true},
		{"93.184.216.34", true},
		{"2606:4700:4700::1111", true},
	}
	for _, tc := range tests {
		addr := netip.MustParseAddr(tc.ip)
		if got := IsPublicIP(addr); got != tc.want {
			t.Errorf("IsPublicIP(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}
}

func TestSafeClientBlocksLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := NewSafeClient(5 * time.Second)
	_, err := client.Get(srv.URL)
	if err == nil {
		t.Fatal("expected safe client to block loopback request, got nil error")
	}
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress, got %v", err)
	}
}

func TestHostMatches(t *testing.T) {
	tests := []struct {
		host   string
		domain string
		want   bool
	}{
		{"tiktok.com", "tiktok.com", true},
		{"www.tiktok.com", "tiktok.com", true},
		{"vm.tiktok.com:443", "tiktok.com", true},
		{"evil-tiktok.com", "tiktok.com", false},
		{"tiktok.com.evil.org", "tiktok.com", false},
		{"WWW.INSTAGRAM.COM", "instagram.com", true},
		{"eeinstagram.com", "instagram.com", false},
	}
	for _, tc := range tests {
		if got := HostMatches(tc.host, tc.domain); got != tc.want {
			t.Errorf("HostMatches(%q, %q) = %v, want %v", tc.host, tc.domain, got, tc.want)
		}
	}
}

func TestExpandURLFallsBackToGetOn405(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/short":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			http.Redirect(w, r, "/final?clean=1", http.StatusFound)
		case "/final":
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, err := ExpandURL(context.Background(), srv.Client(), srv.URL+"/short")
	if err != nil {
		t.Fatalf("ExpandURL failed: %v", err)
	}
	want := srv.URL + "/final?clean=1"
	if got != want {
		t.Errorf("ExpandURL = %q, want %q", got, want)
	}
}
