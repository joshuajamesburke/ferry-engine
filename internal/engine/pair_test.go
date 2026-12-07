package engine

import (
	"fmt"
	"testing"

	"go.mau.fi/mautrix-gmessages/pkg/libgm"
)

func TestStartFailureCodes(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code string
	}{
		// libgm wraps these, as StartGaiaPairing does.
		{fmt.Errorf("failed to prepare gaia pairing: %w", libgm.ErrNoDevicesFound), "no_account_pairing"},
		{libgm.ErrNoDevicesFound, "no_account_pairing"},
		{libgm.ErrPhoneNotFound, "no_phone"},
		{libgm.ErrPhoneInactive, "phone_inactive"},
		{libgm.ErrPairingInitTimeout, "phone_not_responding"},
		{fmt.Errorf("something else"), "unknown"},
	} {
		if got := startFailure(tc.err).Code; got != tc.code {
			t.Errorf("startFailure(%v) = %q, want %q", tc.err, got, tc.code)
		}
	}
}
