package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"time"
)

func main() {
	fmt.Println(runtime.Version(), runtime.GOOS, runtime.GOARCH)

	// LookPath calls faccessat2 on GOOS=linux and skips it on GOOS=android: Android's app seccomp filter blocks that syscall.
	path, err := exec.LookPath("sh")
	fmt.Println("lookpath sh:", path, err)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupHost(ctx, os.Args[1])
	if err != nil {
		fmt.Println("lookup failed:", err)
		os.Exit(1)
	}
	fmt.Println("lookup ok:", len(addresses), "addresses")
}
