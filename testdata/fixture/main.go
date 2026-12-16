// A neutral local test image. It has no Runner or Natrixor integration.
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(2)
	}
	switch os.Args[1] {
	case "write":
		if len(os.Args) != 4 {
			os.Exit(2)
		}
		if e := os.WriteFile(os.Args[2], []byte(os.Args[3]), 0600); e != nil {
			panic(e)
		}
		fmt.Println("written")
	case "read":
		if len(os.Args) != 3 {
			os.Exit(2)
		}
		b, e := os.ReadFile(os.Args[2])
		if e != nil {
			panic(e)
		}
		fmt.Println(string(b))
	case "fail":
		fmt.Fprintln(os.Stderr, "expected failure")
		os.Exit(7)
	case "serve":
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ready") })
		if e := http.ListenAndServe(":8080", nil); e != nil {
			panic(e)
		}
	case "probe":
		if len(os.Args) != 3 {
			os.Exit(2)
		}
		port := os.Args[2]
		client := &http.Client{Timeout: time.Second}
		ready := false
		for i := 0; i < 100; i++ {
			r, e := client.Get("http://127.0.0.1:" + port)
			if e == nil {
				b, _ := io.ReadAll(r.Body)
				r.Body.Close()
				if r.StatusCode == 200 && strings.TrimSpace(string(b)) == "ready" {
					ready = true
					break
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !ready {
			fmt.Fprintln(os.Stderr, "loopback probe failed")
			os.Exit(1)
		}
		addrs, _ := net.InterfaceAddrs()
		for _, addr := range addrs {
			n, ok := addr.(*net.IPNet)
			if !ok || n.IP.IsLoopback() || n.IP.To4() == nil {
				continue
			}
			c, e := net.DialTimeout("tcp4", net.JoinHostPort(n.IP.String(), port), time.Second)
			if e == nil {
				c.Close()
				fmt.Fprintln(os.Stderr, "port reachable outside loopback")
				os.Exit(1)
			}
		}
		fmt.Println("loopback-only TCP confirmed")
	case "sleep":
		for {
			time.Sleep(time.Second)
		}
	default:
		os.Exit(2)
	}
}
