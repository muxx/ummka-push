// Command sleep provides the integer-second preStop delay in the shell-free image.
package main

import (
	"os"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		os.Exit(2)
	}
	seconds, err := strconv.ParseUint(os.Args[1], 10, 32)
	if err != nil {
		os.Exit(2)
	}
	time.Sleep(time.Duration(seconds) * time.Second)
}
