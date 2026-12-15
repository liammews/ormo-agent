package main

import (
	"context"
	"testing"
)

// Windows process names carry .exe; they match the same services.
func TestServiceSignatureIgnoresExe(t *testing.T) {
	for name, want := range map[string]string{"ollama.exe": "ollama", "Ollama.EXE": "ollama", "ollama": "ollama", "ormo-agent.exe": ""} {
		got, _, ok := matchServiceSignature(context.Background(), procCandidate{sample: ProcessSample{Name: name}})
		if got != want || ok != (want != "") {
			t.Errorf("%s: got %q, %v", name, got, ok)
		}
	}
}

func TestLoopbackOrVirtual(t *testing.T) {
	for name, want := range map[string]bool{
		"lo": true, "lo0": true, "Loopback Pseudo-Interface 1": true,
		"veth1234": true, "vEthernet (WSL)": true, "docker0": true, "br-abc": true,
		"eth0": false, "en0": false, "Ethernet": false, "Wi-Fi": false, "Local Area Connection": false,
	} {
		if got := isLoopbackOrVirtual(name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
}
