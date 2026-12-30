//go:build ignore

// The directory guests have neither curl nor an XChaCha20 reader. Inspect
// the published manifest independently of the runner's reference journal.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func main() {
	if os.Args[1] == "manifest" {
		name := "manifests/" + os.Args[2] + ".json"
		data, err := os.ReadFile("/archive/shared/" + name)
		must(err)
		key, err := base64.StdEncoding.DecodeString(os.Getenv("SRV_STORE_ENCRYPTION_KEY"))
		must(err)
		aead, err := chacha20poly1305.NewX(key)
		must(err)
		n := aead.NonceSize()
		if len(data) < n {
			log.Fatal("truncated manifest")
		}
		plain, err := aead.Open(nil, data[:n], data[n:], []byte(name))
		must(err)
		var manifest struct {
			ID    string          `json:"id"`
			Disks json.RawMessage `json:"disks"`
		}
		must(json.Unmarshal(plain, &manifest))
		fmt.Print("HA-MANIFEST ")
		must(json.NewEncoder(os.Stdout).Encode(manifest))
		return
	}
	client := http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", os.Getenv("SRV_VM_RUNNER_SOCKET"))
		},
	}}
	resp, err := client.Post("http://runner/vm/ha-"+os.Args[1]+"-v1", "application/json", os.Stdin)
	must(err)
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	must(err)
	fmt.Printf("HA-REPLY %d %s\n", resp.StatusCode, body)
}
