package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"

	"github.com/cli/go-gh/v2/pkg/api"
)

// minimal repo struct just to get repository ID
type repoInfo struct {
	ID int64 `json:"id"`
}

// list env vars response
type envVarsResponse struct {
	TotalCount int `json:"total_count"`
	Variables  []struct {
		Name      string `json:"name"`
		Value     string `json:"value"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	} `json:"variables"`
}

// list env secrets response (names only – no values!)
type envSecretsResponse struct {
	TotalCount int `json:"total_count"`
	Secrets    []struct {
		Name      string `json:"name"`
		CreatedAt string `json:"created_at"`
		UpdatedAt string `json:"updated_at"`
	} `json:"secrets"`
}

// list branch policies response
type branchPoliciesResponse struct {
	TotalCount     int `json:"total_count"`
	BranchPolicies []struct {
		ID     int64  `json:"id"`
		Name   string `json:"name"`
		NodeID string `json:"node_id"`
	} `json:"branch_policies"`
}

func splitOwnerRepo(s string) (string, string, error) {
	parts := strings.SplitN(s, "/", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid repo %q, expected owner/repo", s)
	}
	return parts[0], parts[1], nil
}

func main() {
	var (
		fromRepo           string
		toRepo             string
		fromEnv            string
		toEnv              string
		copyBranchPolicies bool
	)

	flag.StringVar(&fromRepo, "from-repo", "", "source repository in owner/repo format")
	flag.StringVar(&toRepo, "to-repo", "", "destination repository in owner/repo format")
	flag.StringVar(&fromEnv, "from-env", "", "source environment name")
	flag.StringVar(&toEnv, "to-env", "", "destination environment name")
	flag.BoolVar(&copyBranchPolicies, "copy-branch-policies", false, "also copy deployment branch policies")
	flag.Parse()

	if fromRepo == "" || toRepo == "" || fromEnv == "" || toEnv == "" {
		fmt.Fprintf(os.Stderr, "Usage: gh env-copy --from-repo owner/src --to-repo owner/dest --from-env staging --to-env staging [--copy-branch-policies]\n")
		os.Exit(1)
	}

	fromOwner, fromName, err := splitOwnerRepo(fromRepo)
	check(err)
	toOwner, toName, err := splitOwnerRepo(toRepo)
	check(err)

	client, err := api.DefaultRESTClient()
	check(err)

	fmt.Printf("Source:      %s (%s)\n", fromRepo, fromEnv)
	fmt.Printf("Destination: %s (%s)\n\n", toRepo, toEnv)

	// 1. Get repo IDs (needed for /repositories/{id}/... endpoints)
	src := getRepoInfo(client, fromOwner, fromName)
	dst := getRepoInfo(client, toOwner, toName)

	// 2. Ensure destination environment exists (and optionally enable branch policies)
	ensureEnvironment(*client, toOwner, toName, toEnv, copyBranchPolicies)

	// 3. Copy environment variables
	copyEnvVars(*client, src.ID, dst.ID, fromEnv, toEnv)

	// 4. Optionally copy deployment branch policies
	if copyBranchPolicies {
		copyDeploymentBranchPolicies(client, fromOwner, fromName, toOwner, toName, fromEnv, toEnv)
	}

	// 5. List secrets (names only; user must recreate values manually)
	listSecretNames(client, src.ID, fromEnv)
}

func check(err error) {
	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func getRepoInfo(client *api.RESTClient, owner, name string) repoInfo {
	var info repoInfo
	path := fmt.Sprintf("repos/%s/%s", owner, name)
	err := client.Get(path, &info)
	check(err)
	return info
}

// ensureEnvironment creates/updates the destination env.
// If enableBranchPolicies is true, it also enables custom branch policies.
func ensureEnvironment(client api.RESTClient, owner, name, env string, enableBranchPolicies bool) {
	fmt.Printf("Ensuring destination environment %q exists in %s/%s...\n", env, owner, name)
	path := fmt.Sprintf("repos/%s/%s/environments/%s", owner, name, env)

	body := map[string]any{}
	if enableBranchPolicies {
		// Enable custom branch policies for this environment
		body["deployment_branch_policy"] = map[string]bool{
			"protected_branches":     false,
			"custom_branch_policies": true,
		}
	}

	var resp map[string]any
	buf, err := json.Marshal(body)
	if err != nil {
		log.Fatalf("failed to marshal  payload %v: %v", body, err)
	}
	err = client.Put(path, bytes.NewReader(buf), &resp)
	if err != nil {
		log.Fatalf("failed to create/update environment %q: %v", env, err)
	}

	fmt.Println("✓ Destination environment ready")
}

func copyEnvVars(client api.RESTClient, srcRepoID, dstRepoID int64, fromEnv, toEnv string) {
	fmt.Printf("\nListing variables in source environment %q...\n", fromEnv)

	var vars envVarsResponse
	srcPath := fmt.Sprintf("repositories/%d/environments/%s/variables", srcRepoID, fromEnv)
	err := client.Get(srcPath, &vars)
	check(err)

	if vars.TotalCount == 0 {
		fmt.Println("No environment variables to copy.")
		return
	}

	fmt.Printf("Found %d environment variables. Copying to %q...\n", vars.TotalCount, toEnv)

	for _, v := range vars.Variables {
		dstPath := fmt.Sprintf("repositories/%d/environments/%s/variables", dstRepoID, toEnv)
		payload := map[string]string{
			"name":  v.Name,
			"value": v.Value,
		}

		buf, err := json.Marshal(payload)
		if err != nil {
			log.Printf("failed to marshal variable %q payload: %v", v.Name, err)
			continue
		}
		// POST will create (or fail if exists). You could add conflict handling if needed.
		err = client.Post(dstPath, bytes.NewReader(buf), nil)
		if err != nil {
			log.Printf("failed to create/update variable %q: %v", v.Name, err)
			continue
		}
		fmt.Printf("  ✓ %s\n", v.Name)
	}
	fmt.Println("✓ Environment variables copied")
}

func listSecretNames(client *api.RESTClient, srcRepoID int64, fromEnv string) {
	fmt.Printf("\nListing secrets in source environment %q (values cannot be copied)...\n", fromEnv)

	var secrets envSecretsResponse
	path := fmt.Sprintf("repositories/%d/environments/%s/secrets", srcRepoID, fromEnv)
	err := client.Get(path, &secrets)
	if err != nil {
		// Non-fatal: maybe you don't have permissions
		fmt.Printf("Could not list secrets: %v\n", err)
		return
	}

	if secrets.TotalCount == 0 {
		fmt.Println("No environment secrets.")
		return
	}

	fmt.Printf("Found %d secrets. You must recreate these manually in the destination env:\n", secrets.TotalCount)
	for _, s := range secrets.Secrets {
		fmt.Printf("  - %s\n", s.Name)
	}
}

// copyDeploymentBranchPolicies copies deployment branch policies from one env to another.
func copyDeploymentBranchPolicies(
	client *api.RESTClient,
	fromOwner, fromRepo, toOwner, toRepo, fromEnv, toEnv string,
) {
	fmt.Printf("\nCopying deployment branch policies from %s/%s (%s) → %s/%s (%s)...\n",
		fromOwner, fromRepo, fromEnv, toOwner, toRepo, toEnv)

	// 1. List policies on source env
	var srcPolicies branchPoliciesResponse
	listPath := fmt.Sprintf("repos/%s/%s/environments/%s/deployment-branch-policies", fromOwner, fromRepo, fromEnv)
	if err := client.Get(listPath, &srcPolicies); err != nil {
		log.Printf("Could not list deployment branch policies on source env: %v", err)
		return
	}

	if srcPolicies.TotalCount == 0 {
		fmt.Println("No deployment branch policies to copy.")
		return
	}

	fmt.Printf("Found %d deployment branch policies. Creating them on destination env...\n", srcPolicies.TotalCount)

	// 2. Create each policy on destination env
	for _, p := range srcPolicies.BranchPolicies {
		createPath := fmt.Sprintf("repos/%s/%s/environments/%s/deployment-branch-policies", toOwner, toRepo, toEnv)
		body := map[string]string{
			"name": p.Name, // pattern or branch/tag name
		}
		buf, err := json.Marshal(body)
		if err != nil {
			log.Fatalf("failed to marshal environment payload: %v", err)
		}

		if err = client.Post(createPath, bytes.NewReader(buf), nil); err != nil {
			log.Printf("  ✗ failed to create branch policy %q on destination: %v", p.Name, err)
			continue
		}
		fmt.Printf("  ✓ %s\n", p.Name)
	}

	fmt.Println("✓ Deployment branch policies copied")
}
