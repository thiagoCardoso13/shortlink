// Command delayproxy forwards TCP connections and delays every chunk of data by a fixed time in each direction.
// The benchmarks use it to put the database "far away": a cache matters most when a lookup costs a network round
// trip, and on a laptop PostgreSQL is a few hundred microseconds away.
package main

import (
	"flag"
	"io"
	"log"
	"net"
	"time"
)

func main() {
	listen := flag.String("listen", ":5432", "address to listen on")
	target := flag.String("target", "db:5432", "address to forward to")
	delay := flag.Duration("delay", 2500*time.Microsecond, "delay added in each direction (round trip = 2x)")
	flag.Parse()
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("forwarding %s -> %s with %v each way", *listen, *target, *delay)
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go handle(c, *target, *delay)
	}
}

func handle(client net.Conn, target string, delay time.Duration) {
	server, err := net.Dial("tcp", target)
	if err != nil {
		log.Printf("dial: %v", err)
		client.Close()
		return
	}
	done := make(chan struct{}, 2)
	go func() { pipe(server, client, delay); done <- struct{}{} }()
	go func() { pipe(client, server, delay); done <- struct{}{} }()
	<-done
	client.Close()
	server.Close()
}

type chunk struct {
	at   time.Time
	data []byte
}

// pipe reads from src immediately and writes to dst once the chunk is `delay` old, so the delay is added to
// latency without throttling throughput (a plain sleep per read would cap the bandwidth).
func pipe(dst io.Writer, src io.Reader, delay time.Duration) {
	ch := make(chan chunk, 4096)
	go func() {
		defer close(ch)
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				ch <- chunk{time.Now().Add(delay), append([]byte(nil), buf[:n]...)}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range ch {
		if d := time.Until(c.at); d > 0 {
			time.Sleep(d)
		}
		if _, err := dst.Write(c.data); err != nil {
			return
		}
	}
}
