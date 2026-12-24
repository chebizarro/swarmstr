//go:build experimental_fips && linux

package runtime

import "testing"

func TestFIPSGatewaySocketRejectsOtherInterfaces(t *testing.T) {
	for _, iface := range []string{"lo", "does_not_exist"} {
		if _, err := fipsGatewaySocketControl(iface, nil); err == nil {
			t.Fatalf("accepted %q", iface)
		}
	}
}
