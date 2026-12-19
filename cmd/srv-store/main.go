// srv-store serves an OpenSSH forced command or extracts a local backup dump.
package main

import (
	"context"
	"fmt"
	"os"

	"srv/internal/offsite"
	"srv/internal/transfer"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: srv-store NAME DIRECTORY read|append|full | srv-store --extract-dump DIRECTORY ID")
		os.Exit(2)
	}
	var err error
	if os.Args[1] == "--extract-dump" {
		var s *offsite.Store
		s, err = offsite.Open(offsite.Config{Directory: os.Args[2], EncryptionKey: os.Getenv("SRV_STORE_ENCRYPTION_KEY")})
		if err == nil {
			var ctx context.Context
			ctx, err = transfer.StandaloneContext(context.Background())
			if err == nil {
				err = s.ExtractDump(ctx, os.Args[3], os.Stdout)
			}
		}
	} else {
		err = offsite.ServeSSH(os.Args[1], os.Args[2], os.Args[3], os.Getenv("SSH_ORIGINAL_COMMAND"), os.Stdin, os.Stdout)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
