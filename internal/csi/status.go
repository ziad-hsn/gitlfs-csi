package csi

import "google.golang.org/grpc/codes"

// volumeStays reports whether the kubelet goes on treating a volume as possibly published after
// NodePublishVolume answered with code. After these codes it calls NodeUnpublishVolume before it
// forgets the volume; after any other error it forgets the volume at once and calls nothing.
func volumeStays(code codes.Code) bool {
	switch code {
	case codes.Canceled, codes.DeadlineExceeded, codes.Unavailable, codes.ResourceExhausted, codes.Aborted:
		return true
	}
	return false
}
