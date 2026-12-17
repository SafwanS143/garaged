// Command vapid makes the Web Push (VAPID) key pair and stores the private
// key in SSM Parameter Store as a SecureString. The key never touches the
// disk, the repo or the Terraform state; the Lambdas read it from SSM, and
// the PWA gets the public half from GET /push/key.
//
//	cd api && AWS_PROFILE=garaged go run ./cmd/vapid
//
// Run it once, before the first `terraform apply` that has the alerts. It
// refuses to replace an existing key: every phone's subscription is tied to
// the key it subscribed with, so a new key means everyone has to turn
// notifications off and on again. -rotate replaces it anyway (after a leak).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/SafwanS143/garaged/api/internal/api"
)

func main() {
	name := flag.String("name", "/garaged/vapid-private-key", "SSM parameter name (Terraform var vapid_key_param)")
	region := flag.String("region", "ca-central-1", "AWS region")
	rotate := flag.Bool("rotate", false, "replace an existing key (every phone must re-enable notifications)")
	flag.Parse()

	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*region))
	if err != nil {
		fail(err)
	}
	client := ssm.NewFromConfig(cfg)

	key, private, err := api.NewVAPIDKey()
	if err != nil {
		fail(err)
	}
	_, err = client.PutParameter(ctx, &ssm.PutParameterInput{
		Name:        name,
		Type:        ssmtypes.ParameterTypeSecureString, // encrypted with the account's aws/ssm KMS key
		Value:       &private,
		Overwrite:   aws.Bool(*rotate),
		Description: aws.String("garaged Web Push VAPID private key (api/cmd/vapid)"),
	})
	var exists *ssmtypes.ParameterAlreadyExists
	if errors.As(err, &exists) {
		fmt.Fprintf(os.Stderr, "%s already exists; keeping it. Use -rotate to replace it.\n", *name)
		os.Exit(1)
	}
	if err != nil {
		fail(err)
	}
	fmt.Printf("stored the private key in %s\npublic key: %s\n", *name, key.PublicKey())
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "vapid:", err)
	os.Exit(1)
}
