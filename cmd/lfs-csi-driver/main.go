// Command lfs-csi-driver is a node-only CSI driver that mounts a Git LFS repository at a pinned
// commit into pods as a read-only inline ephemeral volume.
package main

import (
	"flag"
	"fmt"
	"os"
)

func main() {
	version := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *version {
		fmt.Println("lfs-csi-driver (development build)")
		return
	}
	fmt.Fprintln(os.Stderr, "lfs-csi-driver: the CSI services are not implemented yet")
	os.Exit(2)
}
