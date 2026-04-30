package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"go-spreadsheet-llm-encoder/encoder"
)

func main() {
	var output string
	var k int
	var vanilla bool

	flag.StringVar(&output, "output", "", "Output file path")
	flag.StringVar(&output, "o", "", "Output file path")
	flag.IntVar(&k, "k", 2, "Neighborhood distance parameter")
	flag.BoolVar(&vanilla, "vanilla", false, "Produce vanilla markdown-like encoding")
	flag.Parse()

	if flag.NArg() < 1 {
		fmt.Fprintln(os.Stderr, "usage: spreadsheet-llm-encode [--output path] [--k n] [--vanilla] <excel-file>")
		os.Exit(2)
	}

	excelFile := flag.Arg(0)
	if output == "" {
		if vanilla {
			output = stringsTrimExt(excelFile) + "_vanilla.txt"
		} else {
			output = stringsTrimExt(excelFile) + "_spreadsheetllm.json"
		}
	}

	if vanilla {
		if _, err := encoder.VanillaEncode(excelFile, output); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if _, err := encoder.SpreadsheetLLMEncode(excelFile, output, k, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func stringsTrimExt(path string) string {
	ext := filepath.Ext(path)
	return path[:len(path)-len(ext)]
}
