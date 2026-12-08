package test_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront"
	"github.com/aws/aws-sdk-go-v2/service/cloudfront/types"
	"github.com/gruntwork-io/terratest/modules/random"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/gruntwork-io/terratest/modules/terraform"
	test_structure "github.com/gruntwork-io/terratest/modules/test-structure"
	"github.com/kr/pretty"
)

func TestDefaults(t *testing.T) {
	ctx := context.Background()

	// Setup terratest
	rootFolder := "../"
	terraformFolderRelativeToRoot := "examples/simple"

	tempTestFolder := test_structure.CopyTerraformFolderToTemp(t, rootFolder, terraformFolderRelativeToRoot)

	terraformOptions := &terraform.Options{
		TerraformDir: tempTestFolder,
		Upgrade:      false,
		NoColor:      os.Getenv("CI") == "true",
		Vars: map[string]interface{}{
			"namespace": strings.ToLower(random.UniqueID()),
		},
	}

	// At the end of the test, run `terraform destroy` to clean up any resources that were created
	defer terraform.DestroyContext(t, ctx, terraformOptions)

	// Run `terraform init` and `terraform apply`, then a plan that must show no
	// changes: the module once shipped a standing viewer_certificate diff (#150),
	// and idempotency is the guard for that whole class of bug.
	terraform.InitAndApplyAndIdempotentContext(t, ctx, terraformOptions)

	// Print out the Terraform Output values
	_, _ = pretty.Print(terraform.OutputAllContext(t, ctx, terraformOptions))

	// AWS Session
	cfg, err := config.LoadDefaultConfig(
		context.Background(),
		config.WithRegion("us-east-1"),
	)

	if err != nil {
		t.Fatal(err)
	}

	// Upload two test files to the S3 bucket
	s3Client := s3.NewFromConfig(cfg)
	bucketID := terraform.OutputContext(t, ctx, terraformOptions, "s3_bucket_id")

	indexTxt := random.UniqueID()
	testTxt := random.UniqueID()

	_, err = s3Client.PutObject(
		context.Background(),
		&s3.PutObjectInput{
			Bucket: aws.String(bucketID),
			Key:    aws.String("index.html"),
			Body:   strings.NewReader(indexTxt),
		},
	)
	defer func() {
		_, derr := s3Client.DeleteObject(
			context.Background(),
			&s3.DeleteObjectInput{
				Bucket: aws.String(bucketID),
				Key:    aws.String("index.html"),
			})
		if derr != nil {
			t.Log("failed to delete index.html")
			t.Log(derr)
		} else {
			t.Log("deleted index.html")
		}
	}()
	if err != nil {
		t.Fatal(err)
	}

	_, err = s3Client.PutObject(
		context.Background(),
		&s3.PutObjectInput{
			Bucket: aws.String(bucketID),
			Key:    aws.String("test.txt"),
			Body:   strings.NewReader(testTxt),
		},
	)
	defer func() {
		_, derr := s3Client.DeleteObject(
			context.Background(),
			&s3.DeleteObjectInput{
				Bucket: aws.String(bucketID),
				Key:    aws.String("test.txt"),
			})
		if derr != nil {
			t.Log("failed to delete test.txt")
			t.Log(derr)
		} else {
			t.Log("deleted test.txt")
		}
	}()
	if err != nil {
		t.Fatal(err)
	}

	// Ensure that the distribution is ready
	cloudfrontClient := cloudfront.NewFromConfig(cfg)
	cloudfrontID := terraform.OutputContext(t, ctx, terraformOptions, "cloudfront_distribution_id")
	waitForDistributionDeployed(t, cloudfrontClient, cloudfrontID)
	assertViewerCertificate(t, cloudfrontClient, cloudfrontID)

	// Make test HTTPS requests
	defaultDomainName := terraform.OutputContext(t, ctx, terraformOptions, "cloudfront_distribution_domain_name")
	aliasDomainName := terraform.OutputContext(t, ctx, terraformOptions, "cloudfront_distribution_alias_domain_name")
	names := []string{defaultDomainName, aliasDomainName}

	for _, domainName := range names {
		// Test the / default
		indexResp := httpGetBodyWithRetry(t, fmt.Sprintf("https://%s/", domainName))
		if indexTxt != string(indexResp) {
			t.Fatal(makediff(indexTxt, string(indexResp)))
		} else {
			t.Log("success GET index.html")
		}

		// Test the /text.txt
		textResp := httpGetBodyWithRetry(t, fmt.Sprintf("https://%s/test.txt", domainName))
		if testTxt != string(textResp) {
			t.Fatal(makediff(testTxt, string(textResp)))
		} else {
			t.Log("success GET test.txt")
		}
	}
}

// waitForDistributionDeployed polls the CloudFront distribution until its status
// is "Deployed", up to ~10 minutes, failing the test if it never deploys.
func waitForDistributionDeployed(t *testing.T, client *cloudfront.Client, id string) {
	t.Helper()
	for range 60 {
		output, err := client.GetDistribution(context.Background(), &cloudfront.GetDistributionInput{
			Id: aws.String(id),
		})
		if err != nil {
			t.Fatal(err)
		}

		t.Log("Current distribution status: " + *output.Distribution.Status)

		if *output.Distribution.Status == "Deployed" {
			return
		}

		time.Sleep(10 * time.Second)
	}

	t.Fatal("timeout: Distribution is not ready")
}

// assertViewerCertificate checks the live distribution's certificate config: the
// ACM cert must be the only certificate attached. CloudFront normalizes
// CloudFrontDefaultCertificate to false whenever an ACM arn is present, so a
// module that sets both ships a permanent phantom plan diff to every consumer
// (#150) — and applying that diff on an aliased distribution risks the cert.
func assertViewerCertificate(t *testing.T, client *cloudfront.Client, id string) {
	t.Helper()
	output, err := client.GetDistribution(context.Background(), &cloudfront.GetDistributionInput{
		Id: aws.String(id),
	})
	if err != nil {
		t.Fatal(err)
	}

	vc := output.Distribution.DistributionConfig.ViewerCertificate
	if vc == nil {
		t.Fatal("distribution has no viewer certificate config")
	}
	if aws.ToBool(vc.CloudFrontDefaultCertificate) {
		t.Fatal("CloudFrontDefaultCertificate is true; expected the ACM certificate to be the only one attached")
	}
	if aws.ToString(vc.ACMCertificateArn) == "" {
		t.Fatal("ACMCertificateArn is empty; expected the ACM certificate to be attached")
	}
	if vc.MinimumProtocolVersion != types.MinimumProtocolVersionTLSv122021 {
		t.Fatalf("MinimumProtocolVersion is %v; expected TLSv1.2_2021", vc.MinimumProtocolVersion)
	}
	t.Log("viewer certificate config verified: ACM-only, TLSv1.2_2021 floor")
}

// httpGetBodyWithRetry GETs url and returns the response body, retrying on error
// for up to ~5 minutes. The alias domain is a freshly-created Route53 record, so
// its DNS may not have propagated when the test runs and the request can
// transiently fail to resolve; poll instead of failing on the first miss (same
// manual-poll style used above to wait for the distribution to deploy). Each
// attempt is bounded by a client timeout so a stalled connect can't hang the loop.
func httpGetBodyWithRetry(t *testing.T, url string) []byte {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second}
	for range 30 {
		resp, err := client.Get(url)
		if err != nil {
			t.Logf("GET %s not ready yet (%v); retrying", url, err)
			time.Sleep(10 * time.Second)
			continue
		}

		body, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			t.Fatal(rerr)
		}
		return body
	}

	t.Fatalf("timeout: GET %s never succeeded", url)
	return nil
}

func makediff(want interface{}, got interface{}) string {
	s := fmt.Sprintf("\nwant: %# v", pretty.Formatter(want))
	s = fmt.Sprintf("%s\ngot: %# v", s, pretty.Formatter(got))
	diffs := pretty.Diff(want, got)
	s += "\ndifferences: "
	for _, d := range diffs {
		s = fmt.Sprintf("%s\n  - %s", s, d)
	}
	return s
}
