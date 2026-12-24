package main

import "fmt"

// version is overridden at build time via -ldflags.
var version = "0.0.0-dev"

func main() {
	fmt.Printf("warpcode version %s\n", version)
}
