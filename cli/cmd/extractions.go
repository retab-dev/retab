//go:build !retab_oagen_cli_extractions

package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	retab "github.com/retab-dev/retab/clients/go"
	"github.com/spf13/cobra"
)

var extractionsCmd = &cobra.Command{
	Use:   "extractions",
	Short: "Extract structured JSON from documents using your defined schema",
	Long: `Run schema-driven JSON extractions over documents.

An extraction takes a document (uploaded blob, URL, or pre-built document
descriptor) plus a JSON schema and returns a JSON object conforming to the
schema. Results are persisted server-side and can be listed, fetched, and
introspected for per-field provenance.

Typical flow: ` + "`retab extractions create`" + ` to run a one-shot extraction,
` + "`retab extractions stream`" + ` when latency matters and you want progressive
output, ` + "`retab extractions sources`" + ` to inspect where each field came from.`,
}

func newExtractionRequest(cmd *cobra.Command) (retab.ExtractionsCreateParams, error) {
	metaPairs, _ := cmd.Flags().GetStringArray("metadata")
	metadata, err := parseKVStringList(metaPairs)
	if err != nil {
		return retab.ExtractionsCreateParams{}, err
	}
	model, err := requireNonBlankFlag(cmd, "model")
	if err != nil {
		return retab.ExtractionsCreateParams{}, err
	}
	nConsensus, _ := cmd.Flags().GetInt("n-consensus")
	instructions, _ := cmd.Flags().GetString("instructions")
	bustCache, _ := cmd.Flags().GetBool("bust-cache")
	// --json-schema-file, --messages-file, and --document-file all accept "-"
	// for stdin, but stdin can only be consumed once: whichever reads first
	// (resolveSchema, then messages, then resolveDocument) drains it, leaving
	// the others with EOF and a misleading "empty JSON input" error. Reject any
	// ambiguous combination up front. The earlier guard missed --document-file,
	// so `--json-schema-file - --document-file -` slipped through.
	if err := ensureSingleStdinFlag(cmd, "json-schema-file", "messages-file", "document-file"); err != nil {
		return retab.ExtractionsCreateParams{}, err
	}
	schema, err := resolveSchema(cmd)
	if err != nil {
		return retab.ExtractionsCreateParams{}, err
	}
	messagesFile, _ := cmd.Flags().GetString("messages-file")
	var messages []map[string]interface{}
	if messagesFile != "" {
		arr, err := readJSONArray(messagesFile)
		if err != nil {
			return retab.ExtractionsCreateParams{}, fmt.Errorf("--messages-file: %w", err)
		}
		for _, m := range arr {
			obj, ok := m.(map[string]any)
			if !ok {
				return retab.ExtractionsCreateParams{}, fmt.Errorf("--messages-file: each item must be a JSON object")
			}
			messages = append(messages, obj)
		}
	}
	doc, err := resolveDocument(cmd)
	if err != nil {
		return retab.ExtractionsCreateParams{}, err
	}
	jsonSchema, ok := schema.(map[string]interface{})
	if !ok {
		return retab.ExtractionsCreateParams{}, fmt.Errorf("json schema must be a JSON object")
	}
	params := retab.ExtractionsCreateParams{
		Document:           doc,
		JSONSchema:         jsonSchema,
		Model:              ptr(model),
		Instructions:       ptr(instructions),
		Metadata:           &metadata,
		AdditionalMessages: messages,
		BustCache:          ptr(bustCache),
		Background:         primitiveBackgroundParam(cmd),
	}
	// Only send bounded int params when the user actually set them. The legacy
	// --image-resolution-dpi flag is accepted for compatibility but ignored.
	if cmd.Flags().Changed("n-consensus") {
		params.NConsensus = ptr(nConsensus)
	}
	// Sent only when set: an unconditional false would put deep_extraction on
	// every request body this CLI writes.
	if cmd.Flags().Changed("deep-extraction") {
		deepExtraction, _ := cmd.Flags().GetBool("deep-extraction")
		params.DeepExtraction = ptr(deepExtraction)
	}
	// Same "sent only when set" rule. --agentic-extraction is registered on
	// `create` only; Changed is false for an unregistered flag, so the stream
	// command never sends it. No client-side checks: the server owns the model
	// aliases and decides from the stored document whether the agent runs and
	// how its pages are counted, and it implies deep_extraction, so the CLI
	// does not add that field either.
	if cmd.Flags().Changed("agentic-extraction") {
		agenticExtraction, _ := cmd.Flags().GetBool("agentic-extraction")
		params.AgenticExtraction = ptr(agenticExtraction)
	}
	return params, nil
}

// extractionsCreateRequestTimeout is how long `extractions create` waits for
// its one request. A deep or agentic extraction of a large spreadsheet or CSV
// runs synchronously only and can take up to about 40 minutes, past the SDK's
// 30-minute default client timeout, so create waits up to the server's own
// 60-minute request ceiling. --background answers at once; --timeout-seconds
// bounds only the --wait polling. The --deep-extraction and
// --agentic-extraction help name this limit.
const extractionsCreateRequestTimeout = 60 * time.Minute

var extractionsCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create an extraction",
	Long: `Extract structured JSON from a document given a JSON schema.

The document source is one of ` + "`--file`" + ` (upload + extract in one call),
` + "`--url`" + ` (download by URL server-side), ` + "`--file-id`" + ` (reuse a
previously-uploaded blob — see ` + "`retab files upload`" + `), or
` + "`--document-file`" + ` (pre-built JSON document descriptor).

The schema comes from ` + "`--json-schema`" + ` (literal) or
` + "`--json-schema-file`" + ` (path, or ` + "`-`" + ` for stdin). Schemas can be
hand-written or generated by ` + "`retab schemas generate`" + `.

Identical requests return a cached server-side result, so re-running the same
document + schema is fast and free but yields the SAME output. Pass
` + "`--bust-cache`" + ` to force a fresh extraction (e.g. when re-testing a schema
change).

For streaming output (one event per line, useful on slow extractions), see
` + "`retab extractions stream`" + `.`,
	Example: `  # Upload and extract in one call
  retab extractions create \
    --file ./invoice.pdf \
    --json-schema-file ./invoice-schema.json \
    --model gpt-4o

  # Reuse an already-uploaded file
  retab extractions create \
    --file-id file_abc123 \
    --json-schema-file ./schema.json \
    --model gpt-4o

 # Multiple metadata key=value tags for audit
  retab extractions create \
    --file ./doc.pdf --json-schema-file ./s.json --model gpt-4o \
    --metadata customer=acme --metadata env=prod

  # Agentic extraction of a long document with large repeated arrays
  # (runs can take several minutes: run in the background and wait)
  retab extractions create \
    --file ./ledger.docx \
    --json-schema-file ./ledger-schema.json \
    --model retab-large \
    --agentic-extraction \
    --background --wait --timeout-seconds 3600`,
	RunE: runE(func(cmd *cobra.Command, args []string) error {
		req, err := newExtractionRequest(cmd)
		if err != nil {
			return err
		}
		client, err := newClient(cmd, retab.WithHTTPClient(requestHTTPClient(cmd, extractionsCreateRequestTimeout)))
		if err != nil {
			return err
		}
		ctx, cancel := ctxFor(cmd)
		defer cancel()
		policy, err := sourcePolicyFromFlag(cmd)
		if err != nil {
			return err
		}
		var options []retab.RequestOption
		if policy != nil {
			options = append(options, retab.WithRequestBody(map[string]any{"sources": policy}))
		}
		result, err := client.Extractions.Create(ctx, &req, options...)
		if err != nil {
			return err
		}
		return maybeWaitForPrimitiveCreate(cmd, extractionWaitSpec, result)
	}),
}

var extractionsStreamCmd = &cobra.Command{
	Use:   "stream",
	Short: "Stream an extraction; emits one JSON object per line",
	Long: `Stream an extraction as newline-delimited JSON (NDJSON).

Each line on stdout is one complete JSON event describing the in-progress
extraction state — pipe through ` + "`jq`" + ` or any line-oriented tool. Prefer
this over ` + "`retab extractions create`" + ` when extractions run longer than a
few seconds and you want partial results visible as they land.

Flags and document/schema resolution are identical to
` + "`retab extractions create`" + `, except ` + "`--agentic-extraction`" + `:
agentic extraction does not support streaming.`,
	Example: `  # Stream an extraction, line by line
  retab extractions stream \
    --file ./contract.pdf \
    --json-schema-file ./schema.json \
    --model gpt-4o

  # Pipe events through jq as they arrive
  retab extractions stream \
    --file-id file_abc123 --json-schema-file ./s.json --model gpt-4o \
    | jq -c 'select(.type == "delta")'`,
	RunE: runE(func(cmd *cobra.Command, args []string) error {
		req, err := newExtractionRequest(cmd)
		if err != nil {
			return err
		}
		// The generated SDK's CreateStream discards the response body, so the
		// CLI streams the endpoint itself: POST the create body with
		// stream=true and copy each event line to stdout as it arrives.
		doc, err := retab.InferMIMEData(req.Document)
		if err != nil {
			return fmt.Errorf("invalid document: %w", err)
		}
		body := map[string]any{
			"document":    doc,
			"json_schema": req.JSONSchema,
			"stream":      true,
		}
		if req.Model != nil {
			body["model"] = *req.Model
		}
		if req.Instructions != nil {
			body["instructions"] = *req.Instructions
		}
		if req.NConsensus != nil {
			body["n_consensus"] = *req.NConsensus
		}
		if req.Metadata != nil {
			body["metadata"] = *req.Metadata
		}
		if len(req.AdditionalMessages) > 0 {
			body["additional_messages"] = req.AdditionalMessages
		}
		if req.BustCache != nil {
			body["bust_cache"] = *req.BustCache
		}
		// deep_extraction is registered on this command by
		// addExtractionBodyFlags and the stream route honors it (it even has a
		// deep-spreadsheet-specific 400), so leaving it out of this
		// hand-assembled body made `--deep-extraction` a flag that was accepted
		// and silently discarded: the stream ran the ordinary single-shot
		// extraction and nothing said so.
		if req.DeepExtraction != nil {
			body["deep_extraction"] = *req.DeepExtraction
		}
		policy, err := sourcePolicyFromFlag(cmd)
		if err != nil {
			return err
		}
		if policy != nil {
			body["sources"] = policy
		}
		return cliStreamLinesRequest(cmd, http.MethodPost, "/v1/extractions/stream", nil, body, cmd.OutOrStdout())
	}),
}

var extractionsListCmd = &cobra.Command{
	Use:   "list",
	Short: "List extractions",
	Long: `List extractions, newest first by default.

Results are paginated using cursors: pass ` + "`--after`" + ` with the last
extraction id from the previous page to fetch the next page, or ` + "`--before`" + `
to walk backwards. Filter by arbitrary tags set at create time with
` + "`--metadata`" + ` (repeatable).`,
	Example: `  # Most recent 25 extractions
  retab extractions list --limit 25

  # Filter by metadata tag set at create time
  retab extractions list --metadata customer=acme --metadata env=prod

  # Page from a known extraction id
  retab extractions list --after extr_xyz789 --limit 50`,
	RunE: runE(func(cmd *cobra.Command, args []string) error {
		// --before and --after are opposite pagination directions; sending both
		// leaves the server to pick one and silently returns a page the caller did
		// not ask for. Every other list command rejects the pair here (see
		// validateBeforeAfterMutex); this one was missing the check.
		if err := validateBeforeAfterMutex(cmd); err != nil {
			return err
		}
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		ctx, cancel := ctxFor(cmd)
		defer cancel()
		params := retab.ExtractionsListParams{PaginationParams: collectListParams(cmd)}
		if err := validateListDateRange(cmd); err != nil {
			return err
		}
		params.Filename, params.FromDate, params.ToDate = collectFileDateListFilters(cmd)
		metaPairs, _ := cmd.Flags().GetStringArray("metadata")
		md, err := parseKVStringList(metaPairs)
		if err != nil {
			return err
		}
		if len(md) > 0 {
			raw, err := json.Marshal(md)
			if err != nil {
				return err
			}
			params.Metadata = ptr(string(raw))
		}
		result, err := client.Extractions.List(ctx, &params)
		if err != nil {
			return err
		}
		return printPrimitiveListResult(cmd, result)
	}),
}

var extractionsGetCmd = &cobra.Command{
	Use:   "get <extraction-id>",
	Short: "Get an extraction by id",
	Long: `Fetch a single extraction by id.

Returns the full extraction record — request parameters, the resolved JSON
output, model + usage info, and metadata. For per-field provenance (which
page or region of the source document each value came from), use
` + "`retab extractions sources`" + ` instead.`,
	Example: `  # Fetch a known extraction
  retab extractions get extr_xyz789

  # Save the JSON output before deleting
  retab extractions get extr_xyz789 > backup.json`,
	Args: cobra.ExactArgs(1),
	RunE: runE(func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		ctx, cancel := ctxFor(cmd)
		defer cancel()
		result, err := client.Extractions.Get(ctx, args[0], nil)
		if err != nil {
			return err
		}
		return printJSON(result)
	}),
}

var extractionsSourcesCmd = &cobra.Command{
	Use:   "sources <extraction-id>",
	Short: "Get or compute sources for an extraction",
	Long: `Without --mode, return the existing synchronous sources response.
With --mode, create or join a durable sources job. Use --background to return
immediately, or --poll to read its current snapshot. Processing completion
does not guarantee a match for every field. Cited mode can incur citation charges.`,
	Example: `  retab extractions sources extr_123
  retab extractions sources extr_123 --mode located --background
  retab extractions sources extr_123 --mode located --poll --job-id src_123
  retab extractions sources extr_123 --mode cited --background`,
	Args: cobra.ExactArgs(1),
	RunE: runE(func(cmd *cobra.Command, args []string) error {
		mode, _ := cmd.Flags().GetString("mode")
		jobID, _ := cmd.Flags().GetString("job-id")
		background, _ := cmd.Flags().GetBool("background")
		retry, _ := cmd.Flags().GetBool("retry")
		poll, _ := cmd.Flags().GetBool("poll")
		if mode != "" && mode != "located" && mode != "cited" {
			return fmt.Errorf("--mode must be located or cited")
		}
		if mode == "" && (jobID != "" || background || retry || poll) {
			return fmt.Errorf("--mode is required with job options")
		}
		if poll && (background || retry) {
			return fmt.Errorf("--poll cannot be combined with --background or --retry")
		}
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		ctx, cancel := ctxFor(cmd)
		defer cancel()
		var result *retab.SourcesResponse
		switch {
		case mode == "":
			result, err = client.Extractions.Sources.Get(ctx, args[0], nil)
		case poll:
			params := &retab.ExtractionSourcesGetParams{Mode: ptr(retab.ExtractionSourcesMode(mode))}
			if jobID != "" {
				params.JobID = &jobID
			}
			result, err = client.Extractions.Sources.Get(ctx, args[0], params)
		default:
			params := &retab.ExtractionSourcesCreateParams{Mode: ptr(retab.CreateSourcesRequestMode(mode)), Background: &background, Retry: &retry}
			if jobID != "" {
				params.JobID = &jobID
			}
			result, err = client.Extractions.Sources.Create(ctx, args[0], params)
		}
		if err != nil {
			return err
		}
		return printJSON(result)
	}),
}

var extractionsDeleteCmd = &cobra.Command{
	Use:   "delete <extraction-id>",
	Short: "Delete an extraction",
	Long: `Permanently delete an extraction.

Destructive and irreversible. The extraction output, sources, and metadata
are removed from the server. The underlying source document, if uploaded as a
file, is not affected. Take a local backup with ` + "`retab extractions get`" + `
first if you may need the result later.

Pass ` + "`--yes`" + ` to skip the confirmation prompt in scripts and CI -
otherwise the command refuses to delete when stdin is not a terminal.`,
	Example: `  # Back up, then delete
  retab extractions get extr_xyz789 > backup.json
  retab extractions delete extr_xyz789

  # Skip the prompt in scripts
  retab extractions delete extr_xyz789 --yes`,
	Args: cobra.ExactArgs(1),
	RunE: runE(func(cmd *cobra.Command, args []string) error {
		if err := confirmDestructive(cmd, "extraction", args[0]); err != nil {
			return err
		}
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		ctx, cancel := ctxFor(cmd)
		defer cancel()
		if err := deleteWithRetryOn404(ctx, func() error {
			return client.Extractions.Delete(ctx, args[0])
		}); err != nil {
			return err
		}
		confirmDeleted("extraction", args[0])
		return nil
	}),
}

var extractionsCancelCmd = &cobra.Command{
	Use:   "cancel <extraction-id>",
	Short: "Cancel an extraction",
	Long: `Cancel a pending or in-flight extraction. Cancelling an extraction
that has already reached a terminal status (completed, error, or cancelled) is
an idempotent no-op: the API returns the existing record unchanged.`,
	Example: `  # Cancel a running extraction
  retab extractions cancel extr_xyz789`,
	Args: cobra.ExactArgs(1),
	RunE: runE(func(cmd *cobra.Command, args []string) error {
		client, err := newClient(cmd)
		if err != nil {
			return err
		}
		ctx, cancel := ctxFor(cmd)
		defer cancel()
		result, err := client.Extractions.CreateCancel(ctx, args[0])
		if err != nil {
			return err
		}
		return printJSON(result)
	}),
}

func addExtractionBodyFlags(cmd *cobra.Command) {
	cmd.Flags().String("sources-mode", "", "automatic sources policy: located (default) or cited")
	addDocumentFlags(cmd)
	addSchemaFlags(cmd)
	cmd.Flags().String("model", "", "model identifier (required)")
	cmd.Flags().String("image-resolution-dpi", "", "ignored legacy image resolution DPI")
	_ = cmd.Flags().MarkHidden("image-resolution-dpi")
	cmd.Flags().Var(&boundedIntFlagValue{min: 1, max: 16}, "n-consensus", "consensus count (1-16)")
	cmd.Flags().String("instructions", "", "extra instructions")
	cmd.Flags().Bool("bust-cache", false, "bypass server-side cache")
	cmd.Flags().StringArray("metadata", nil, "metadata key=value (repeatable)")
	cmd.Flags().String("messages-file", "", "JSON array of additional_messages (or - for stdin)")
	// --excel-windowing / --auto-chunk-rows are deliberately absent: the
	// excel_windowing and auto_chunk_rows request fields were retired from the
	// public contract (they are no longer in public/docs/api-reference/openapi.json
	// and were dropped from every generated client), so this overlay has no
	// parameter to send them through. They are removed rather than hidden-and-
	// ignored like --image-resolution-dpi: that flag is inert, whereas
	// --excel-windowing=auto changes the response shape to {"data": [...]}, so
	// silently accepting it would hand callers a differently-shaped body than
	// they asked for. An unknown-flag error is the honest failure.
	// The spreadsheet behaviour is stated here because it is not the same
	// computation as the PDF path: an xlsx/CSV runs the row-window pipeline
	// (fixed 50-row chunks, one extraction each, concatenated back into the
	// caller's schema shape) rather than the conversational page windowing,
	// and that pipeline has no consensus vote and no background/stream mode.
	// The response shape is the caller's schema on both paths — it was not
	// always: the reduce used to hand back {"data": [<chunk output>, ...]}.
	cmd.Flags().Bool("deep-extraction", false, `optimizes for accuracy over latency in documents with very large arrays. A spreadsheet (xlsx/CSV) is instead extracted in fixed 50-row windows, which runs synchronously only (no --background, no stream) and returns no consensus. A large one can take up to about 40 minutes; retab extractions create waits up to 60 minutes for it`)
	_ = cmd.MarkFlagRequired("model")
}

func init() {
	addExtractionBodyFlags(extractionsCreateCmd)
	addPrimitiveBackgroundFlag(extractionsCreateCmd)
	addPrimitiveCreateWaitFlags(extractionsCreateCmd)
	// create only, not addExtractionBodyFlags: agentic extraction does not
	// support streaming, so `retab extractions stream --agentic-extraction` is
	// an unknown-flag error rather than a flag the server would reject.
	extractionsCreateCmd.Flags().Bool("agentic-extraction", false, "agentic extraction for long documents with large repeated arrays: an agent reads the document, writes and runs extraction code, and checks the output against the schema. Accepts every document type extraction accepts; images and scanned pages are read with OCR. Implies --deep-extraction. Requires --model retab-large; no --n-consensus above 1, no --instructions or --messages-file. Runs can take several minutes: combine with --background --wait --timeout-seconds 3600, except for a spreadsheet or CSV, which runs synchronously only (no --background) and can take up to about 40 minutes (this command waits up to 60 minutes for it): the agent reads it where agentic extraction is available; otherwise, or when the agent does not finish, it runs in the same 50-row windows as --deep-extraction. Runs the standard deep extraction instead where agentic extraction is not available (including when your organization already has too many agentic extractions running at once), when the schema has no top-level array of objects, when it does not apply to the document (for example a short document), or when it cannot finish. Once the agent takes the request, HTML, MHTML, audio and emails without paged attachments are counted and billed like text files, one page per 3,000 characters, even if the request then falls back. A request the agent does not take (for example where agentic extraction is not available, or when the schema has no top-level array of objects), and a background run that times out and is run again, are counted and billed like any standard deep extraction, which counts each of those documents as one page.")
	addExtractionBodyFlags(extractionsStreamCmd)

	addListFlags(extractionsListCmd, false)
	extractionsSourcesCmd.Flags().String("mode", "", "compute located (free) or cited sources")
	extractionsSourcesCmd.Flags().String("job-id", "", "pin the request to a sources job identity")
	extractionsSourcesCmd.Flags().Bool("background", false, "return immediately while computation continues")
	extractionsSourcesCmd.Flags().Bool("retry", false, "retry terminal incomplete or failed work")
	extractionsSourcesCmd.Flags().Bool("poll", false, "read the current job snapshot without starting work")
	extractionsListCmd.Flags().StringArray("metadata", nil, "metadata key=value filter (repeatable)")
	extractionsDeleteCmd.Flags().BoolP("yes", "y", false, "skip the confirmation prompt (required when stdin is not a TTY)")

	extractionsWaitCmd := primitiveWaitCommand(extractionWaitSpec)
	addPrimitiveWaitTuningFlags(extractionsWaitCmd, false)

	// Lead with the canonical lifecycle order shared by every primitive
	// (create, get, list, cancel, wait) so `--help` reads the same
	// across extractions/parses/splits/…; the extraction-only verbs slot in
	// next to their kin — stream beside create, sources beside get.
	extractionsCmd.AddCommand(extractionsCreateCmd, extractionsStreamCmd, extractionsGetCmd, extractionsSourcesCmd, extractionsListCmd, extractionsDeleteCmd, extractionsCancelCmd, extractionsWaitCmd)
	rootCmd.AddCommand(extractionsCmd)
}
