package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--help" || os.Args[1] == "-h") {
		fmt.Println("hgerrit - Headless Gerrit local code review engine")
		return
	}
	fmt.Fprintln(os.Stderr, "hgerrit scaffold initialized")
}
