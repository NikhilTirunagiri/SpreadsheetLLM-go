package main

import (
	"flag"
	"fmt"
	"net/http"

	"go-spreadsheet-llm-encoder/server"
)

func main() {
	var addr string
	flag.StringVar(&addr, "addr", ":8080", "HTTP listen address")
	flag.Parse()

	fmt.Printf("Spreadsheet LLM server listening on %s\n", addr)
	if err := http.ListenAndServe(addr, server.NewHandler()); err != nil {
		panic(err)
	}
}
