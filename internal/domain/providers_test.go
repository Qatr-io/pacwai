package domain

import "testing"

func TestValidateProviderInput(t *testing.T) {
	if err := validateProviderInput("Main Gateway", "main-gateway", "https://gw.example.com/v1"); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	if err := validateProviderInput("x", "Main-Gateway", "https://gw.example.com"); err == nil {
		t.Fatal("uppercase slug accepted")
	}
	if err := validateProviderInput("", "main-gateway", "https://gw.example.com"); err == nil {
		t.Fatal("empty name accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "ftp://gw.example.com"); err == nil {
		t.Fatal("non-http scheme accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "https://"); err == nil {
		t.Fatal("host-less URL accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "not a url"); err == nil {
		t.Fatal("garbage URL accepted")
	}
	if err := validateProviderInput("x", "main-gateway", "https://user:pass@gw.example.com/v1"); err == nil {
		t.Fatal("URL with embedded credentials accepted")
	}
}
