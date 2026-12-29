package oauth

import "testing"

func TestURLValidation(t *testing.T) {
	for _, tt := range []struct {
		raw      string
		redirect bool
		metadata bool
		insecure bool
	}{
		{"https://:", false, false, false},
		{"https://:/cb", false, false, false},
		{"https://:443/cb", false, false, false},
		{"https://[]/cb", false, false, false},
		{"https:///cb", false, false, false},
		{"http://:80/cb", false, false, false},
		{"https://app.example:/cb", false, false, false},
		{"https://app.example:abc/cb", false, false, false},
		{"https://app.example:-1/cb", false, false, false},
		{"https://app.example:65536/cb", false, false, false},
		{"https://app.example:99999999999999999999/cb", false, false, false},
		{"http://localhost:/cb", false, false, false},
		{"http://localhost:65536/cb", false, false, false},
		{"https://[::1]:/cb", false, false, false},
		{"https://app.example/cb#fragment", false, false, false},
		{"https://app.example/cb#", false, false, false},
		{"http://[::1]/cb#", false, false, false},
		{"https://app.example/cb", true, true, true},
		{"https://app.example:443/cb", true, true, true},
		{"https://app.example:0/cb", true, true, true},
		{"https://app.example:65535/cb", true, true, true},
		{"https://[::1]:443/cb", true, true, true},
		{"https://app.example/cb?state=1", true, true, true},
		{"https://app.example/cb%23fragment", true, true, true},
		{"https://app.example/cb?state=%23", true, true, true},
		{"http://localhost:1/cb", true, false, true},
		{"http://127.0.0.1:8080/cb", true, false, true},
		{"http://[::1]:8080/cb", true, false, true},
		{"http://app.example/cb", false, false, true},
		{"https://app.example", true, false, false},
		{"https://app.example/", true, false, false},
	} {
		t.Run(tt.raw, func(t *testing.T) {
			if got := validRedirect(tt.raw); got != tt.redirect {
				t.Errorf("validRedirect() = %t, want %t", got, tt.redirect)
			}
			if got := isMetadataURL(tt.raw, false); got != tt.metadata {
				t.Errorf("isMetadataURL(false) = %t, want %t", got, tt.metadata)
			}
			if got := isMetadataURL(tt.raw, true); got != tt.insecure {
				t.Errorf("isMetadataURL(true) = %t, want %t", got, tt.insecure)
			}
		})
	}
}
