// orchd: lease orchestrator + docker agent in one binary.
//
//	orchd orchestrator -config /config/config.json
//	orchd agent            (configured through environment variables)
package main

import (
	"fmt"
	"os"
)

const version = "2.0.0"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	switch os.Args[1] {
	case "orchestrator":
		runOrchestrator(os.Args[2:])
	case "agent":
		runAgent()
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: orchd orchestrator [-config path] | orchd agent | orchd version")
	os.Exit(2)
}
