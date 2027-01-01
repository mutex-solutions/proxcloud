package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

const reply = "buildpacks-go v1"

func main() {
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, reply) })
	log.Fatal(http.ListenAndServe("0.0.0.0:"+os.Getenv("PORT"), nil))
}
