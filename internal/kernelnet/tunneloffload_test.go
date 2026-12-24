// Copyright 2026 The osvbng Authors
// Licensed under the GNU Affero General Public License v3.0 or later.
// SPDX-License-Identifier: AGPL-3.0-or-later

package kernelnet

import (
	"errors"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// fakeFeatures answers the ethtool commands of an interface with these
// features, and keeps the last ETHTOOL_SFEATURES it was given.
func fakeFeatures(t *testing.T, features []string, setErr error) *[]byte {
	t.Helper()
	set := new([]byte)
	was := ethtoolRaw
	t.Cleanup(func() { ethtoolRaw = was })
	ethtoolRaw = func(_ string, b []byte) error {
		switch get32(b) {
		case unix.ETHTOOL_GSSET_INFO:
			put32(b[16:], uint32(len(features)))
		case unix.ETHTOOL_GSTRINGS:
			for i, f := range features {
				copy(b[12+i*ethGStringLen:], f)
			}
		case unix.ETHTOOL_SFEATURES:
			*set = append([]byte{}, b...)
			return setErr
		}
		return nil
	}
	return set
}

// L2TP-SPREAD-5: the one feature is asked off, by its place among the
// kernel's names, and no other is touched.
func TestTunnelPortOffloadOffClearsThatFeatureAlone(t *testing.T) {
	features := strings.Split(strings.Repeat("other ", 40), " ")[:40]
	features[37] = tunnelPortFeature
	set := fakeFeatures(t, features, nil)
	if err := TunnelPortOffloadOff("ens2f1np1"); err != nil {
		t.Fatal(err)
	}
	b := *set
	if len(b) != 8+8*2 || get32(b[4:]) != 2 {
		t.Fatalf("asked with %d octets and %d words, want two words", len(b), get32(b[4:]))
	}
	for i, want := range []uint32{0, 0, 1 << 5, 0} {
		if got := get32(b[8+4*i:]); got != want {
			t.Errorf("word %d is %#x, want %#x", i, got, want)
		}
	}
}

// A card without the feature is left alone, and a refusal is told.
func TestTunnelPortOffloadOffLeavesACardWithoutItAndSaysWhatRefused(t *testing.T) {
	set := fakeFeatures(t, []string{"rx-checksum"}, nil)
	if err := TunnelPortOffloadOff("eth0"); err != nil || *set != nil {
		t.Errorf("gave %v and asked %v, want nothing asked", err, *set)
	}
	fakeFeatures(t, []string{tunnelPortFeature}, unix.EPERM)
	if err := TunnelPortOffloadOff("eth0"); !errors.Is(err, unix.EPERM) {
		t.Errorf("gave %v, want the kernel's refusal", err)
	}
}
