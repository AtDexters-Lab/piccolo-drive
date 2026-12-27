// slowline stands between two programs and behaves like an internet line.
package main

import (
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/AtDexters-Lab/piccolo-drive/internal/slowline"
)

func main() {
	listen := flag.String("listen", ":7444", "address to listen on")
	to := flag.String("to", "127.0.0.1:7443", "where to pass everything on")
	down := flag.Float64("down", 50, "Mbit/s towards the computer that connects")
	up := flag.Float64("up", 50, "Mbit/s from it")
	delay := flag.Duration("delay", 20*time.Millisecond, "one-way delay")
	flag.Parse()
	x, err := slowline.New(*listen, *to, *down, *up, *delay)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("listening on", x.Addr())
	var d0, u0 int64
	for range time.Tick(5 * time.Second) {
		d, u := x.Moved()
		if d != d0 || u != u0 {
			log.Printf("down %.1f Mbit/s, up %.1f Mbit/s", float64(d-d0)*8/5e6, float64(u-u0)*8/5e6)
		}
		d0, u0 = d, u
	}
}
