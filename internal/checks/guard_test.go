package checks

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"testing"
)

type addressVectors struct {
	Addresses []struct {
		Address  string `json:"address"`
		Agent    string `json:"agent"`
		External string `json:"external"`
		Note     string `json:"note"`
	} `json:"addresses"`
	Resolutions []struct {
		Host     string   `json:"host"`
		Answers  []string `json:"answers"`
		Agent    string   `json:"agent"`
		External string   `json:"external"`
		Note     string   `json:"note"`
	} `json:"resolutions"`
}

func loadVectors(t *testing.T) addressVectors {
	t.Helper()
	raw, err := os.ReadFile("testdata/address-vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var v addressVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Addresses) == 0 || len(v.Resolutions) == 0 {
		t.Fatal("no vectors")
	}
	return v
}

func verdict(err error) string {
	if err == nil {
		return "allowed"
	}
	var b *BlockedError
	if errors.As(err, &b) {
		return "blocked"
	}
	return "error: " + err.Error()
}

func TestPolicyAddressVectors(t *testing.T) {
	v := loadVectors(t)
	agent, external := AgentPolicy(), ExternalPolicy(nil)
	for _, c := range v.Addresses {
		a, err := netip.ParseAddr(c.Address)
		if err != nil {
			t.Fatalf("%s: %v", c.Address, err)
		}
		if got := verdict(agent.Check(a)); got != c.Agent {
			t.Errorf("agent %s (%s): got %s, want %s", c.Address, c.Note, got, c.Agent)
		}
		if got := verdict(external.Check(a)); got != c.External {
			t.Errorf("external %s (%s): got %s, want %s", c.Address, c.Note, got, c.External)
		}
	}
}

func TestResolutionVectors(t *testing.T) {
	v := loadVectors(t)
	answers := map[string][]netip.Addr{}
	for _, c := range v.Resolutions {
		for _, s := range c.Answers {
			answers[c.Host] = append(answers[c.Host], netip.MustParseAddr(s))
		}
	}
	lookup := func(_ context.Context, host string) ([]netip.Addr, error) { return answers[host], nil }
	for _, c := range v.Resolutions {
		for _, tc := range []struct {
			name   string
			policy *Policy
			want   string
		}{{"agent", AgentPolicy(), c.Agent}, {"external", ExternalPolicy(nil), c.External}} {
			r := &Runner{Policy: tc.policy, Lookup: lookup}
			_, err := r.resolve(context.Background(), c.Host)
			if got := verdict(err); got != tc.want {
				t.Errorf("%s %s (%s): got %s, want %s", tc.name, c.Host, c.Note, got, tc.want)
			}
		}
	}
}

func TestExternalPolicyRefusesOwnAddresses(t *testing.T) {
	self := netip.MustParseAddr("203.0.114.7")
	p := ExternalPolicy([]netip.Addr{self})
	if verdict(p.Check(self)) != "blocked" {
		t.Fatal("own address allowed")
	}
	if verdict(p.Check(netip.MustParseAddr("::ffff:203.0.114.7"))) != "blocked" {
		t.Fatal("own address allowed in mapped form")
	}
	if verdict(p.Check(netip.MustParseAddr("203.0.114.8"))) != "allowed" {
		t.Fatal("neighbour refused")
	}
}
