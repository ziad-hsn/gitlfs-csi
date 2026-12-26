package csi

import (
	"testing"

	"google.golang.org/grpc/codes"
)

// The codes after which the kubelet calls NodeUnpublishVolume are the ones it does not treat as
// final: see isFinalError in the kubelet's CSI client.
func TestVolumeStays(t *testing.T) {
	stays := map[codes.Code]bool{
		codes.Canceled: true, codes.DeadlineExceeded: true, codes.Unavailable: true, codes.ResourceExhausted: true, codes.Aborted: true,
	}
	for code := codes.OK + 1; code <= codes.Unauthenticated; code++ {
		if got := volumeStays(code); got != stays[code] {
			t.Errorf("%s: volumeStays is %v, want %v", code, got, stays[code])
		}
	}
}
