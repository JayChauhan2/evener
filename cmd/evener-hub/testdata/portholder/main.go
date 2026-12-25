// Command portholder takes the TCP address in its first argument as soon as it
// is free, writes its process id to the file in the second, and holds the
// address for ten minutes.
package main

import (
	"net"
	"os"
	"strconv"
	"time"
)

func main() {
	deadline := time.Now().Add(10 * time.Minute)
	for time.Now().Before(deadline) {
		listener, err := net.Listen("tcp", os.Args[1])
		if err != nil {
			time.Sleep(time.Millisecond)
			continue
		}
		if err := os.WriteFile(os.Args[2], []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
			panic(err)
		}
		time.Sleep(time.Until(deadline))
		listener.Close()
		return
	}
	os.Exit(1)
}
