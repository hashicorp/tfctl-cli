// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

// Package api implements the tfctl CLI API command.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/posener/complete"

	tfe "github.com/hashicorp/go-tfe/v2"

	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/execsession"
	"github.com/hashicorp/tfctl-cli/internal/pkg/flagvalue"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/heredoc"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
	"github.com/hashicorp/tfctl-cli/internal/pkg/openapi"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
	terraformcfg "github.com/hashicorp/tfctl-cli/internal/pkg/terraform"
	"github.com/hashicorp/tfctl-cli/version"
)

const (
	// MaxPaginateRecords is the default maximum number of records returned
	// when --all is set and --limit is not specified (or is 0).
	MaxPaginateRecords = 2000

	// defaultPaginatePageSize is the maximum page size requested by default
	// when --all is set and no explicit page size is provided.
	defaultPaginatePageSize = 100
)

// Opts stores the options parsed from flags for the API command.
type Opts struct {
	IO            iostreams.IOStreams
	Output        *format.Outputter
	Client        *client.Client
	Quiet         bool
	DryRun        bool
	Headers       []string
	URL           *url.URL
	Attributes    map[string]string
	Relationships map[string]string
	Query         map[string]string
	PathParams    map[string]string
	InputRequest  string
	Method        string
	ResourceType  string
	All           bool
	Limit         int
	PageSize      int
	PageNumber    int

	// Schema, when set, is consulted to infer relationship linkage types and
	// cardinality for -r. Nil falls back to the embedded spec.
	Schema openapi.Schema

	// Authorizer, when set, can permit a noninteractive DELETE based on an
	// active exec session. Nil in tests that don't exercise session behavior.
	Authorizer execsession.Authorizer
}

// NewOpts creates an Opts with required context fields set and nil-dangerous
// maps/slices initialized to empty values.
func NewOpts(io iostreams.IOStreams, output *format.Outputter, apiClient *client.Client) *Opts {
	return &Opts{
		IO:            io,
		Output:        output,
		Client:        apiClient,
		Headers:       []string{},
		Attributes:    map[string]string{},
		Relationships: map[string]string{},
		Query:         map[string]string{},
		PathParams:    map[string]string{},
	}
}

// NewCmdAPI creates the `api` command.
func NewCmdAPI(inv *cmd.Invocation) *cmd.Command {
	opts := &Opts{
		IO:     inv.IO,
		Output: inv.Output,
	}

	// The embedded schema is always used for autocomplete
	oas := openapi.LoadEmbeddedSchema()

	cmd := &cmd.Command{
		Name:      "api",
		ShortHelp: "Perform any API request",
		LongHelp: heredoc.New(inv.IO).Mustf(`
		The {{ template "mdCodeOrBold" "%s api" }} command performs any HCP Terraform API v2 request.

		Use {name} placeholders for path parameters and -p to set their values:

		  tfcloud api /workspaces/{workspace}/runs -p workspace=my-workspace

		Organization resolves automatically from the active profile or local Terraform cloud config.
		Workspaces, teams, projects, and varsets resolve from name to ID. Values that
		already look like IDs (ws-, team-, prj-, varset- prefixes) are used directly.
		`, version.Name),
		Args: cmd.PositionalArguments{
			// Predict paths from the OpenAPI spec for autocompletion.
			Autocomplete: complete.PredictSet(oas.Paths().Keys()...),
			Args: []cmd.PositionalArgument{
				{
					Name:          "PATH",
					Documentation: "API path or URL. Supports {name} path parameter name resolution",
				},
			},
		},
		Flags: cmd.Flags{
			Local: []*cmd.Flag{
				{
					Name:         "header",
					Shorthand:    "H",
					DisplayValue: "'name: value'",
					Description:  "Request header",
					Repeatable:   true,
					Value:        flagvalue.SimpleSlice(nil, &opts.Headers),
				},
				{
					Name:         "input",
					Shorthand:    "i",
					DisplayValue: "BODY",
					Description:  "Raw JSON request body (or - to read from stdin)",
					Value:        flagvalue.Simple("", &opts.InputRequest),
				},
				{
					Name:         "method",
					Shorthand:    "X",
					DisplayValue: "METHOD",
					Description:  "HTTP method to use (e.g. GET, POST, etc.)",
					Value:        flagvalue.Simple("", &opts.Method),
				},
				{
					Name:         "type",
					Shorthand:    "t",
					DisplayValue: "JSON:API TYPE",
					Description:  "Resource type for --attribute JSON:API request bodies. This value is inferred from the path whenever possible.",
					Value:        flagvalue.Simple("", &opts.ResourceType),
				},

				{
					Name:          "all",
					Description:   fmt.Sprintf("Fetch all records. May be slow for large amounts of data. Limited to %d records unless --limit is set.", MaxPaginateRecords),
					Value:         flagvalue.Simple(false, &opts.All),
					IsBooleanFlag: true,
				},
				{
					Name:         "limit",
					DisplayValue: "COUNT",
					Description:  fmt.Sprintf("Maximum number of records to return (requires --all; defaults to %d).", MaxPaginateRecords),
					Value:        flagvalue.Simple(0, &opts.Limit),
					Autocomplete: complete.PredictAnything,
				},
				{
					Name:        "page-size",
					Shorthand:   "s",
					Description: "Number of records to return per page. Default varies by resource; with --all, defaults to 100 (or --limit if smaller).",
					Value:       flagvalue.Simple(0, &opts.PageSize), // page size is determined by the server, so we don't set it by default
				},
				{
					Name:        "page-number",
					Shorthand:   "n",
					Description: "Page number to return. Ignored if --all is set. Default is 1.",
					Value:       flagvalue.Simple(1, &opts.PageNumber),
				},
				{
					Name:         "attribute",
					Shorthand:    "a",
					DisplayValue: "ATTRIBUTE=VALUE",
					Description:  "Attribute for JSON:API request bodies. Implies POST method.",
					Repeatable:   true,
					Value:        flagvalue.SimpleMap(nil, &opts.Attributes),
				},
				{
					Name:         "relationship",
					Shorthand:    "r",
					DisplayValue: "NAME=ID",
					Description:  "Relationship for JSON:API request bodies as name=id (repeatable). Implies POST method. The linkage type is inferred from the schema; override an unresolved one with name:type=id. Comma-separate ids for to-many relationships.",
					Repeatable:   true,
					Value:        flagvalue.SimpleMap(nil, &opts.Relationships),
				},
				{
					Name:         "field",
					Shorthand:    "f",
					DisplayValue: "KEY=VALUE",
					Description:  "Add a query parameter to the request URL",
					Repeatable:   true,
					Value:        flagvalue.SimpleMap(nil, &opts.Query),
				},
				{
					Name:         "pathparam",
					Shorthand:    "p",
					DisplayValue: "KEY=VALUE",
					Description:  "Provide a hint for path parameter resolution. The TFE API typically requires a resource ID for resource-specific requests. Use of the --pathparam flag allows automatic resolution to resource ID from name (workspaces, teams, projects, varsets). This flag can be used to specify an organization and workspace, but these resource IDs will also be automatically resolved from the active profile or local Terraform config if either is present.",
					Repeatable:   true,
					Value:        flagvalue.SimpleMap(nil, &opts.PathParams),
				},
			},
		},
		Examples: []cmd.Example{
			{
				Preamble: "List workspaces in the active profile's organization",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s api /organizations/{organization}/workspaces`, version.Name),
			},
			{
				Preamble: "List runs for a workspace by name (resolved to ID)",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s api /workspaces/{workspace}/runs -p workspace=my-workspace`, version.Name),
			},
			{
				Preamble: "Use a known ID directly (no resolution)",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s api /workspaces/{workspace}/runs -p workspace=ws-abc123`, version.Name),
			},
			{
				Preamble: "Create a project using attributes",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s api /projects -a name=myproject`, version.Name),
			},
			{
				Preamble: "Create a workspace in a project (relationship type inferred from the schema)",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s api /organizations/{organization}/workspaces -a name=foo -r project=prj-12dff4673ab9`, version.Name),
			},
			{
				Preamble: "Add remote state consumer",
				Command: heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s api /workspaces/{workspace}/remote-state-consumers -p 'workspace=my-workspace' -i '{ "data": [
	{
		"type":"remote-state-consumers",
		"id": "ws-glkT5DSQKuY8pAJ"
	}
]}'`, version.Name),
			},
			{
				Preamble: "Create a workspace variable using a JSON:API request body",
				Command: heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s api /vars -i '{ "data": {
	"type":"vars",
	"attributes": {
		"key":"AWS_ACCESS_KEY_ID",
		"value":"FOOBARBAZQUX",
		"category":"env",
		"sensitive":true
	},
	"relationships": {
		"workspace": {
			"data": {
				"id":"ws-mjAtT5DSQKuY8pAJ",
				"type":"workspaces"
			}
		}
	}
}}'`, version.Name),
			},
		},
		RunF: func(_ *cmd.Command, args []string) error {
			if len(args) < 1 {
				return cmd.ErrDisplayUsage
			}

			path := args[0]

			apiClient, err := inv.NewAPIClient()
			if err != nil {
				return fmt.Errorf("failed to create API client: %w", err)
			}

			// Resolve path params ({workspace}, {organization}, etc.) before URL resolution.
			if strings.Contains(path, "{") {
				resolvedPath, resolveErr := resolvePathParamsFromContext(inv.ShutdownCtx, inv.Profile.DefaultOrganization, apiClient, path, opts.PathParams)
				if resolveErr != nil {
					return resolveErr
				}
				path = resolvedPath
			}

			// URL safety validation
			resolvedURL, err := client.ResolveURL(*apiClient.BaseURL, path)
			if err != nil {
				return fmt.Errorf("invalid input path/URL %q", path)
			}

			if resolvedURL.Scheme != "https" {
				return fmt.Errorf("invalid input path/URL %q: must use https scheme", path)
			}

			opts.URL = resolvedURL
			opts.Client = apiClient
			opts.Schema = oas
			opts.Quiet = inv.IsQuiet()
			opts.DryRun = inv.IsDryRun()

			// Allow an active exec session to authorize noninteractive deletes.
			if store, err := execsession.DefaultStore(); err == nil {
				opts.Authorizer = &execsession.EnvAuthorizer{Store: store}
			}

			return RunAPI(inv.ShutdownCtx, opts)
		},
	}

	cmd.AddChild(NewCmdAPISchema(inv))

	return cmd
}

// resolvePathParamsFromContext resolves {param} placeholders using the command context.
// Params preceded by a known resource segment (workspaces, teams, projects, varsets)
// are resolved from name to ID via the API.
func resolvePathParamsFromContext(ctx context.Context, profileOrganization string, apiClient *client.Client, path string, pathParams map[string]string) (string, error) {
	if pathParams == nil {
		pathParams = make(map[string]string)
	}
	paramSegments := client.ParsePathParams(path)

	// Load terraform cloud config once for org/workspace auto-fill.
	cloudCfg, _ := terraformcfg.FindCloudConfig(".")

	// Auto-fill organization from profile or terraform config if not explicit.
	org := ""
	for param, segment := range paramSegments {
		if segment == "organizations" {
			if _, ok := pathParams[param]; !ok {
				if org == "" {
					org = resolveOrg(profileOrganization, cloudCfg)
				}
				if org != "" {
					pathParams[param] = org
				}
			} else {
				org = pathParams[param]
			}
		}
	}
	if org == "" {
		org = resolveOrg(profileOrganization, cloudCfg)
	}

	// Auto-fill workspace from terraform config if not explicit.
	for param, segment := range paramSegments {
		if segment == "workspaces" {
			if _, ok := pathParams[param]; !ok {
				if cloudCfg != nil && cloudCfg.Workspace != "" {
					pathParams[param] = cloudCfg.Workspace
				}
			}
		}
	}

	// Resolve names → IDs for params preceded by known resource segments.
	resolver := client.NewResolver(apiClient, false, false)
	for param, segment := range paramSegments {
		value, ok := pathParams[param]
		if !ok {
			continue
		}
		if !client.IsResolvableSegment(segment) {
			continue
		}
		if client.LooksLikeID(segment, value) {
			continue
		}
		if org == "" {
			return "", fmt.Errorf("organization required to resolve %s name %q; configure a profile or use -p with an organization param", segment, value)
		}
		id, err := lookupResource(ctx, resolver, segment, org, value)
		if err != nil {
			return "", err
		}
		pathParams[param] = id
	}

	return client.ResolvePathParams(path, pathParams)
}

// resolveOrg returns the organization from profile or terraform cloud config.
func resolveOrg(profileOrganization string, cloudCfg *terraformcfg.CloudConfig) string {
	if profileOrganization != "" {
		return profileOrganization
	}
	if cloudCfg != nil && cloudCfg.Organization != "" {
		return cloudCfg.Organization
	}
	return ""
}

// lookupResource resolves a resource name to its ID via the API.
func lookupResource(ctx context.Context, resolver *client.Resolver, segment, org, name string) (string, error) {
	id, err := resolver.ResolveFromName(ctx, segment, org, name)
	if err != nil {
		if errors.Is(err, tfe.ErrNotFound) {
			return "", fmt.Errorf("%s named %q not found in organization %q", segment, name, org)
		}

		return "", err
	}
	if id == nil {
		return "", fmt.Errorf("%s %q resolved to nil ID", segment, name)
	}
	return *id, nil
}

// denyDeleteMessage returns a self-documenting error explaining how a human can
// authorize a noninteractive delete of the given resource class for one session,
// or run it interactively themselves.
func denyDeleteMessage(path, class string) string {
	c := class
	if c == "" {
		c = "<class>"
	}
	return fmt.Sprintf(
		`refusing to DELETE %s in non-interactive mode: no active session permission for resource class %q.

A human can authorize deletes of %q for one session by wrapping the agent:
  tfctl harness exec --allow-delete=%s -- <command>

Or run the delete yourself in an interactive terminal:
  tfctl api %s -X DELETE`,
		path, c, c, c, path)
}

// RunAPI executes a low-level API request with the given options.
func RunAPI(ctx context.Context, opts *Opts) error {
	logger := logging.FromContext(ctx)

	if opts.Limit < 0 {
		return errors.New("--limit must not be negative")
	}
	if opts.Limit > 0 && !opts.All {
		return errors.New("--limit requires --all")
	}

	// Handle -f query fields
	query := opts.URL.Query()
	for key, value := range opts.Query {
		query.Set(key, value)
	}

	// Handle pagination parameters.
	if opts.All {
		if opts.PageNumber > 1 || query.Has("page[number]") {
			query.Del("page[number]")
			fmt.Fprintf(opts.IO.Err(), "%s ignoring --page-number because --all is set\n", opts.IO.ColorScheme().WarningLabel())
		}
	} else if opts.PageNumber > 1 {
		query.Set("page[number]", strconv.Itoa(opts.PageNumber))
	}

	limit := opts.Limit
	if limit == 0 {
		limit = MaxPaginateRecords
	}

	if opts.PageSize > 0 {
		query.Set("page[size]", strconv.Itoa(opts.PageSize))
	} else if opts.All && !query.Has("page[size]") {
		query.Set("page[size]", strconv.Itoa(min(limit, defaultPaginatePageSize)))
	}

	opts.URL.RawQuery = query.Encode()
	method := inferMethod(opts.Method, len(opts.Attributes) > 0 || len(opts.Relationships) > 0, opts.InputRequest != "")

	// Resolve relationship linkage types and cardinality from the schema. The
	// embedded spec is used when no schema was injected (e.g. by the create
	// command or tests).
	var linkages map[string]linkage
	var haveSchema bool
	if len(opts.Relationships) > 0 {
		oas := opts.Schema
		if oas == nil {
			oas = openapi.LoadEmbeddedSchema()
		}
		// Spec paths are relative to the API version base (e.g. /api/v2), which
		// the resolved request URL carries as a prefix; trim it before matching.
		specPath := opts.URL.Path
		if opts.Client != nil && opts.Client.BaseURL != nil {
			specPath = strings.TrimPrefix(specPath, strings.TrimRight(opts.Client.BaseURL.Path, "/"))
		}
		if linkages, haveSchema = relationshipLinkages(oas, method, specPath); haveSchema {
			names := make([]string, 0, len(linkages))
			for name := range linkages {
				names = append(names, name)
			}
			logger.Debug("resolved relationship linkages from schema", "method", method, "path", specPath, "relationships", names)
		} else {
			// Not fatal: the request can still be built if every -r carries an
			// explicit name:type=id. Otherwise buildRelationships returns a clear error.
			logger.Debug("no relationship linkages resolved from schema; explicit types required for -r", "method", method, "path", specPath)
		}
	}

	// Construct a request
	body, contentType, err := buildRequestBody(opts.URL.Path, opts.InputRequest, opts.Attributes, opts.Relationships, opts.ResourceType, linkages, haveSchema, opts.IO.In())
	if err != nil {
		return err
	}

	requestHeaders, err := parseHeaders(opts.Headers)
	if err != nil {
		return err
	}
	if contentType != "" && requestHeaders.Get("Content-Type") == "" {
		requestHeaders.Set("Content-Type", contentType)
	}

	if requestHeaders.Get("Accept") == "" {
		requestHeaders.Set("Accept", "*/*")
	}

	// DELETE requests are gated to prevent accidental data loss. An active exec
	// session can authorize a noninteractive delete; otherwise a human must
	// confirm at an interactive terminal.
	if method == http.MethodDelete {
		class := opts.ResourceType
		if class == "" {
			class = execsession.ClassFromPath(opts.URL.Path)
		}

		decision := execsession.Decision{}
		if opts.Authorizer != nil {
			d, derr := opts.Authorizer.AuthorizeDelete(class)
			if derr != nil {
				return fmt.Errorf("failed to evaluate delete permission: %w", derr)
			}
			decision = d
		}

		switch {
		case decision.Allowed:
			// Authorized by an active session — skip the prompt, but audit it.
			// The audit line is emitted by the nested tfctl while the human is
			// not watching each command, so it must survive --quiet: route it
			// through LoudErr rather than the quiet-aware Err().
			logger.Info("noninteractive DELETE authorized by exec session",
				"session", decision.Token, "class", class, "path", opts.URL.Path)
			fmt.Fprintf(iostreams.UseLoud(opts.IO).Err(), "%s deleting %s (authorized by exec session)\n",
				opts.IO.ColorScheme().WarningLabel(), opts.URL.Path)

		case opts.IO.CanPrompt():
			// Human at the terminal — keep the interactive confirmation.
			logger.Debug("no exec-session authorization for DELETE; prompting for interactive confirmation",
				"class", class, "path", opts.URL.Path, "reason", decision.Reason)
			dryRunWarning := ""
			if opts.DryRun {
				dryRunWarning = " (no actual request will be sent in dry-run mode)"
			}

			confirmation, err := opts.IO.PromptConfirm(fmt.Sprintf("The request must be confirmed because it is a DELETE action%s.\n\nDo you want to continue", dryRunWarning))
			if err != nil {
				return fmt.Errorf("failed to confirm DELETE request: %w", err)
			}
			if !confirmation {
				return errors.New("DELETE request canceled")
			}

		default:
			// Noninteractive and not authorized → self-documenting denial.
			logger.Debug("refusing noninteractive DELETE: no exec-session authorization",
				"class", class, "path", opts.URL.Path, "reason", decision.Reason)
			return errors.New(denyDeleteMessage(opts.URL.Path, class))
		}
	}

	// In dry-run mode, skip mutating requests and report what would have happened.
	if opts.DryRun && isMutationMethod(method) {
		fmt.Fprintf(opts.IO.Err(), "%s would send %s request\n", opts.IO.ColorScheme().DryRunLabel(), method)
		writeDryRunRequest(opts.IO.Err(), method, opts.URL, requestHeaders, body, opts.Output.Redactor())
		opts.Output.ReportRedactions()
		return nil
	}

	// Make the request
	response, err := opts.Client.Do(ctx, &client.Request{
		Method:  method,
		URL:     opts.URL,
		Headers: requestHeaders,
		Body:    body,
	})

	if response != nil && response.Body != nil {
		defer response.Body.Close()
	}

	if err != nil {
		// Non-success response codes are already decoded by the client
		return err
	}

	if opts.All && response.StatusCode >= 200 && response.StatusCode < 300 {
		var truncated bool
		response, truncated, err = paginateResponse(ctx, opts.Client, response, requestHeaders, limit)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if truncated {
			fmt.Fprintf(opts.IO.Err(), "%s output truncated to the first %d record(s); increase --limit or narrow the results with filters\n",
				opts.IO.ColorScheme().WarningLabel(), limit)
		}
	}

	if opts.Quiet && method != http.MethodGet {
		logger.Debug("Quiet mode enabled, rendering skipped")
		return nil
	}

	if response.StatusCode == http.StatusNoContent {
		logger.Debug("No Content response, nothing to display")
		return nil
	}

	if response.ContentLength == 0 {
		logger.Debug("Empty response body, nothing to display")
		return nil
	}

	if !strings.HasPrefix(response.Header.Get("Content-Type"), "application/vnd.api+json") {
		logger.Debug("Response body was not application/vnd.api+json, rendering raw body")
		// A raw body still needs masking. Plan JSON output, for example, holds
		// every value Terraform wrote, including sensitive ones.
		if err := opts.Output.CopyRaw(response.Body, response.Header.Get("Content-Type")); err != nil {
			logger.Debug("Failed to render raw body", "error", err)
		}
		return nil
	}

	body, err = io.ReadAll(response.Body)
	if err != nil {
		return fmt.Errorf("failed to read response body: %w", err)
	}

	// Render the result
	disp, err := format.NewJSONAPIDisplayer(body, logger)
	if err != nil {
		return err
	}

	return opts.Output.Display(disp)
}

func inferMethod(explicit string, hasAttributes, hasInput bool) string {
	if explicit != "" {
		return strings.ToUpper(explicit)
	}
	if hasAttributes || hasInput {
		return http.MethodPost
	}
	return http.MethodGet
}

func inferResourceType(path string) string {
	segments := strings.FieldsFunc(strings.Trim(path, "/"), func(r rune) bool { return r == '/' })
	if len(segments) == 0 {
		return ""
	}
	last := segments[len(segments)-1]
	if len(segments) >= 2 {
		prev := segments[len(segments)-2]
		if !looksLikeCollection(last) && looksLikeCollection(prev) {
			return prev
		}
	}
	return last
}

func looksLikeCollection(segment string) bool {
	return strings.HasSuffix(segment, "s")
}

func parseTypedValue(raw string) any {
	if raw == "null" {
		return nil
	}
	if raw == "true" || raw == "false" {
		return raw == "true"
	}
	if i, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(raw, 64); err == nil {
		return f
	}
	if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err == nil {
			return value
		}
	}
	return raw
}

func buildRequestBody(path, input string, attrs, rels map[string]string, resourceType string, linkages map[string]linkage, haveSchema bool, stdin io.Reader) ([]byte, string, error) {
	if input != "" {
		var data []byte
		var err error
		if input == "-" {
			data, err = io.ReadAll(stdin)
		} else if strings.HasPrefix(input, "{") || strings.HasPrefix(input, "[") {
			data = []byte(input)
		} else {
			data, err = os.ReadFile(input)
		}
		if err != nil {
			return nil, "", err
		}
		return data, "application/vnd.api+json", nil
	}

	if len(attrs) == 0 && len(rels) == 0 {
		return nil, "", nil
	}

	if resourceType == "" {
		resourceType = inferResourceType(path)
	}
	if resourceType == "" {
		return nil, "", errors.New("could not infer resource type from path; use --type")
	}

	data := map[string]any{"type": resourceType}

	if len(attrs) > 0 {
		attributes := make(map[string]any, len(attrs))
		for key, value := range attrs {
			attributes[key] = parseTypedValue(value)
		}
		data["attributes"] = attributes
	}

	if len(rels) > 0 {
		relationships, err := buildRelationships(rels, linkages, haveSchema)
		if err != nil {
			return nil, "", err
		}
		data["relationships"] = relationships
	}

	encoded, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return nil, "", err
	}
	return encoded, "application/vnd.api+json", nil
}

func parseHeaders(values []string) (http.Header, error) {
	headers := make(http.Header)
	for _, item := range values {
		key, value, err := splitPair(item, ':')
		if err != nil {
			return nil, err
		}
		headers.Add(key, strings.TrimSpace(value))
	}
	return headers, nil
}

func splitPair(item string, sep rune) (string, string, error) {
	parts := strings.SplitN(item, string(sep), 2)
	if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
		return "", "", fmt.Errorf("invalid pair %q", item)
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), nil
}

func paginateResponse(ctx context.Context, apiClient *client.Client, initial *http.Response, headers http.Header, limit int) (*http.Response, bool, error) {
	initialBody, err := io.ReadAll(initial.Body)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read response body: %w", err)
	}

	combined, nextURL, err := parsePaginationPayload(initialBody)
	if err != nil {
		initial.Body = io.NopCloser(bytes.NewReader(initialBody))
		return initial, false, err
	}

	truncated := false
	if len(combined) > limit {
		combined = combined[:limit]
		truncated = true
	} else if nextURL == nil {
		// io.ReadAll above consumed initial.Body. There is nothing to paginate
		// (single page, or the payload isn't a paginated collection), so restore
		// the body for the caller to read.
		initial.Body = io.NopCloser(bytes.NewReader(initialBody))
		return initial, false, nil
	}

	for len(combined) < limit && nextURL != nil {
		resp, reqErr := apiClient.Do(ctx, &client.Request{
			Method:  http.MethodGet,
			URL:     nextURL,
			Headers: headers,
		})
		if reqErr != nil {
			return nil, false, reqErr
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close() // Close intermediate response bodies immediately
		if err != nil {
			return nil, false, fmt.Errorf("failed to read response body: %w", err)
		}
		pageData, pageNext, pageErr := parsePaginationPayload(body)
		if pageErr != nil {
			return nil, false, pageErr
		}
		combined = append(combined, pageData...)
		nextURL = pageNext
		if len(combined) > limit {
			combined = combined[:limit]
			truncated = true
		}
		initial = resp
	}

	if nextURL != nil {
		truncated = true
	}

	merged, err := mergePaginatedBody(initialBody, combined, truncated)
	if err != nil {
		return nil, false, err
	}
	initial.Body = io.NopCloser(bytes.NewReader(merged))
	return initial, truncated, nil
}

func parsePaginationPayload(body []byte) ([]any, *url.URL, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, nil, err
	}
	data, ok := payload["data"].([]any)
	if !ok {
		return nil, nil, nil
	}
	links, ok := payload["links"].(map[string]any)
	if !ok {
		return data, nil, nil
	}
	nextRaw, _ := links["next"].(string)
	if nextRaw == "" {
		return data, nil, nil
	}
	nextURL, err := url.Parse(nextRaw)
	if err != nil {
		return nil, nil, err
	}
	return data, nextURL, nil
}

func mergePaginatedBody(body []byte, combined []any, truncated bool) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	payload["data"] = combined
	if meta, ok := payload["meta"].(map[string]any); ok {
		if pagination, ok := meta["pagination"].(map[string]any); ok {
			pagination["page-size"] = len(combined)
			pagination["current-page"] = 1
			pagination["prev-page"] = nil
			pagination["next-page"] = nil
			if !truncated {
				if _, ok := pagination["total-count"]; ok {
					pagination["total-count"] = len(combined)
				}
				if _, ok := pagination["total-pages"]; ok {
					pagination["total-pages"] = 1
				}
			}
		}
	}
	if links, ok := payload["links"].(map[string]any); ok {
		links["next"] = nil
	}
	return json.Marshal(payload)
}

func isMutationMethod(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

// writeDryRunRequest reports the request that would have been sent.
//
// The request is masked with the same rules as a response. A dry run is what a
// careful person does before setting a sensitive variable, so this is the moment
// a secret is most likely to be written to a terminal, and the value being set
// is the secret itself.
func writeDryRunRequest(w io.Writer, method string, u *url.URL, headers http.Header, body []byte, redactor *redact.Redactor) {
	fmt.Fprintf(w, "> %s %s\n", method, u.String())

	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	for _, key := range keys {
		value := strings.Join(headers.Values(key), ", ")
		if masked, ok := redactor.MaskHeader(key, value); ok {
			value = masked
		}
		fmt.Fprintf(w, "> %s: %s\n", key, value)
	}

	if len(body) == 0 {
		return
	}

	fmt.Fprintln(w)
	_, _ = w.Write(formatDryRunBody(body, redactor))
	fmt.Fprintln(w)
}

// formatDryRunBody indents the request body and masks any sensitive value in it.
//
// A body that cannot be parsed cannot be masked, so it is withheld rather than
// printed. Every body this command sends is JSON that it built or that the user
// supplied with --input, so an unparseable body is already a request that would
// fail.
func formatDryRunBody(body []byte, redactor *redact.Redactor) []byte {
	if redactor.Enabled() {
		var decoded any
		if err := json.Unmarshal(body, &decoded); err != nil {
			return []byte("(body withheld: it is not valid JSON, so it cannot be masked. Use --no-redact to show it)")
		}

		before := redactor.Count()
		masked := redactor.Apply(decoded)
		if redactor.Count() != before {
			if formatted, err := json.MarshalIndent(masked, "", "  "); err == nil {
				return formatted
			}
		}
	}

	var formatted bytes.Buffer
	if err := json.Indent(&formatted, body, "", "  "); err == nil {
		return formatted.Bytes()
	}
	return body
}
