package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/desarso/pageup/internal/api"
	"github.com/desarso/pageup/internal/client"
	"github.com/desarso/pageup/internal/sitebundle"
)

type stringListFlag []string

func (list *stringListFlag) String() string {
	return strings.Join(*list, ",")
}

func (list *stringListFlag) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return errors.New("recipient cannot be empty")
		}
		*list = append(*list, part)
	}
	return nil
}

func buildUploadAccess(private bool, recipients []string) (*api.AccessRequest, error) {
	if !private && len(recipients) == 0 {
		return nil, nil
	}
	return &api.AccessRequest{
		Visibility: api.VisibilityPrivate,
		Recipients: recipients,
	}, nil
}

func buildUpdateAccess(private, public bool, recipients []string) (*api.AccessRequest, error) {
	if public && (private || len(recipients) > 0) {
		return nil, errors.New("--public cannot be combined with --private or --to")
	}
	if public {
		return &api.AccessRequest{Visibility: api.VisibilityPublic}, nil
	}
	if private || len(recipients) > 0 {
		return &api.AccessRequest{
			Visibility: api.VisibilityPrivate,
			Recipients: recipients,
		}, nil
	}
	return nil, nil
}

type downloadSummary struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Path        string `json:"path"`
	Name        string `json:"name,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256,omitempty"`
	Visibility  string `json:"visibility,omitempty"`
}

func (command invocation) runGet(args []string) error {
	flags := flag.NewFlagSet("get", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	output := flags.String("output", "", "output file or directory path (use - for stdout)")
	outputShort := flags.String("o", "", "output file or directory path (use - for stdout)")
	stdout := flags.Bool("stdout", false, "write content to standard output")
	force := flags.Bool("force", false, "overwrite an existing file or directory")
	jsonOutput := flags.Bool("json", false, "print download summary as JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: pageup get [-o PATH] [--stdout] [--force] [--json] <URL-or-UUID>")
	}
	if *output != "" && *outputShort != "" {
		return errors.New("use either -o or --output, not both")
	}
	dest := *output
	if dest == "" {
		dest = *outputShort
	}
	toStdout := *stdout || dest == "-"
	if *stdout && dest != "" && dest != "-" {
		return errors.New("--stdout cannot be combined with -o/--output")
	}
	if toStdout && *jsonOutput {
		return errors.New("--json cannot be combined with --stdout or -o -")
	}

	target := flags.Arg(0)
	pageup, config, err := command.configuredClient(target)
	if err != nil {
		return err
	}
	id, kind, err := parseTarget(target, config.Endpoint)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), fileTransferTimeout)
	defer cancel()

	var summary downloadSummary
	switch kind {
	case targetFile:
		file, err := pageup.DownloadFile(ctx, id)
		if err != nil {
			return err
		}
		summary, err = saveDownloadedFile(id, file, dest, toStdout, *force)
		if err != nil {
			return err
		}
	case targetPage:
		page, err := pageup.DownloadPage(ctx, id)
		if err != nil {
			return err
		}
		summary, err = saveDownloadedPage(id, page, dest, toStdout, *force)
		if err != nil {
			return err
		}
	default:
		file, err := pageup.DownloadFile(ctx, id)
		if err == nil {
			summary, err = saveDownloadedFile(id, file, dest, toStdout, *force)
			if err != nil {
				return err
			}
		} else if isNotFoundError(err) {
			page, pageErr := pageup.DownloadPage(ctx, id)
			if pageErr != nil {
				return pageErr
			}
			summary, err = saveDownloadedPage(id, page, dest, toStdout, *force)
			if err != nil {
				return err
			}
		} else {
			return err
		}
	}

	if toStdout {
		return nil
	}
	if *jsonOutput {
		return printJSON(summary)
	}
	fmt.Printf("Saved %s\n", summary.Path)
	return nil
}

func saveDownloadedFile(id string, file *client.DownloadedFile, dest string, toStdout, force bool) (downloadSummary, error) {
	defer file.Body.Close()
	name := safeOutputFileName(file.Name, id)
	mode := fileModeForVisibility(file.Visibility)
	if toStdout {
		size, digest, err := streamVerify(os.Stdout, file.Body, file.SHA256)
		if err != nil {
			return downloadSummary{}, err
		}
		return downloadSummary{
			ID:          id,
			Kind:        "file",
			Path:        "-",
			Name:        name,
			ContentType: file.ContentType,
			Size:        size,
			SHA256:      digest,
			Visibility:  file.Visibility,
		}, nil
	}
	targetPath, err := resolveFileOutputPath(dest, name, force)
	if err != nil {
		return downloadSummary{}, err
	}
	size, digest, err := writeStreamAtomically(targetPath, file.Body, file.SHA256, mode)
	if err != nil {
		return downloadSummary{}, err
	}
	return downloadSummary{
		ID:          id,
		Kind:        "file",
		Path:        targetPath,
		Name:        name,
		ContentType: file.ContentType,
		Size:        size,
		SHA256:      digest,
		Visibility:  file.Visibility,
	}, nil
}

func saveDownloadedPage(id string, page *client.DownloadedPage, dest string, toStdout, force bool) (downloadSummary, error) {
	defer page.Body.Close()
	mode := fileModeForVisibility(page.Visibility)
	if page.Kind == "site" {
		if toStdout {
			return downloadSummary{}, errors.New("multi-page sites cannot be written to stdout; specify -o <directory> or -o <name.zip>")
		}
		archive, err := io.ReadAll(page.Body)
		if err != nil {
			return downloadSummary{}, err
		}
		sum := sha256.Sum256(archive)
		digest := hex.EncodeToString(sum[:])
		if strings.HasSuffix(strings.ToLower(dest), ".zip") {
			targetPath, err := resolveFileOutputPath(dest, id+".site.zip", force)
			if err != nil {
				return downloadSummary{}, err
			}
			if _, _, err := writeStreamAtomically(targetPath, bytes.NewReader(archive), digest, mode); err != nil {
				return downloadSummary{}, err
			}
			return downloadSummary{
				ID:          id,
				Kind:        "site",
				Path:        targetPath,
				ContentType: page.ContentType,
				Size:        int64(len(archive)),
				SHA256:      digest,
				Visibility:  page.Visibility,
			}, nil
		}
		maxExpanded := sitebundle.DefaultMaxBytes
		if expandedBound := int64(len(archive)) * 32; expandedBound > maxExpanded {
			maxExpanded = expandedBound
		}
		site, err := sitebundle.Parse(archive, maxExpanded)
		if err != nil {
			return downloadSummary{}, fmt.Errorf("invalid site archive from server: %w", err)
		}
		targetDir := dest
		if targetDir == "" {
			targetDir = id
		}
		if err := extractSiteDirectory(targetDir, site, page.Visibility, force); err != nil {
			return downloadSummary{}, err
		}
		return downloadSummary{
			ID:          id,
			Kind:        "site",
			Path:        targetDir,
			ContentType: page.ContentType,
			Size:        int64(len(archive)),
			SHA256:      digest,
			Visibility:  page.Visibility,
		}, nil
	}

	defaultName := id + ".html"
	if toStdout {
		size, digest, err := streamVerify(os.Stdout, page.Body, "")
		if err != nil {
			return downloadSummary{}, err
		}
		return downloadSummary{
			ID:          id,
			Kind:        "html",
			Path:        "-",
			Name:        defaultName,
			ContentType: page.ContentType,
			Size:        size,
			SHA256:      digest,
			Visibility:  page.Visibility,
		}, nil
	}
	targetPath, err := resolveFileOutputPath(dest, defaultName, force)
	if err != nil {
		return downloadSummary{}, err
	}
	size, digest, err := writeStreamAtomically(targetPath, page.Body, "", mode)
	if err != nil {
		return downloadSummary{}, err
	}
	return downloadSummary{
		ID:          id,
		Kind:        "html",
		Path:        targetPath,
		Name:        defaultName,
		ContentType: page.ContentType,
		Size:        size,
		SHA256:      digest,
		Visibility:  page.Visibility,
	}, nil
}

func (command invocation) runShare(args []string) error {
	flags := flag.NewFlagSet("share", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	private := flags.Bool("private", false, "restrict access to owner (or --to recipients)")
	public := flags.Bool("public", false, "make accessible to anyone with the URL")
	var to, add, remove stringListFlag
	flags.Var(&to, "to", "set private recipients (key ID, key name, or all; repeatable)")
	flags.Var(&add, "add", "add private recipient(s) (key ID, key name, or all; repeatable)")
	flags.Var(&remove, "remove", "remove private recipient(s) (key ID, key name, or all; repeatable)")
	jsonOutput := flags.Bool("json", false, "print JSON")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: pageup share [--private|--public|--to KEY|--add KEY|--remove KEY] [--json] <URL-or-UUID>")
	}

	modifying := *private || *public || len(to) > 0 || len(add) > 0 || len(remove) > 0
	var request api.AccessRequest
	if modifying {
		if *public && (*private || len(to) > 0 || len(add) > 0 || len(remove) > 0) {
			return errors.New("--public cannot be combined with --private, --to, --add, or --remove")
		}
		if len(to) > 0 && (len(add) > 0 || len(remove) > 0) {
			return errors.New("--to cannot be combined with --add or --remove")
		}
		if *public {
			request = api.AccessRequest{Visibility: api.VisibilityPublic}
		} else if len(add) > 0 || len(remove) > 0 {
			request = api.AccessRequest{
				Visibility:       api.VisibilityPrivate,
				AddRecipients:    add,
				RemoveRecipients: remove,
			}
		} else {
			request = api.AccessRequest{
				Visibility: api.VisibilityPrivate,
				Recipients: to,
			}
		}
	}

	target := flags.Arg(0)
	pageup, config, err := command.configuredClient(target)
	if err != nil {
		return err
	}
	id, kind, err := parseTarget(target, config.Endpoint)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var result api.AccessResponse
	fetch := func(asFile bool) (api.AccessResponse, error) {
		if asFile {
			if modifying {
				return pageup.SetFileAccess(ctx, id, request)
			}
			return pageup.GetFileAccess(ctx, id)
		}
		if modifying {
			return pageup.SetPageAccess(ctx, id, request)
		}
		return pageup.GetPageAccess(ctx, id)
	}

	switch kind {
	case targetFile:
		result, err = fetch(true)
	case targetPage:
		result, err = fetch(false)
	default:
		result, err = fetch(true)
		if isNotFoundError(err) {
			result, err = fetch(false)
		}
	}
	if err != nil {
		return err
	}
	if *jsonOutput {
		return printJSON(result)
	}
	printAccessSummary(os.Stdout, result)
	return nil
}

func printAccessSummary(writer io.Writer, result api.AccessResponse) {
	fmt.Fprintf(writer, "target      %s\n", result.URL)
	fmt.Fprintf(writer, "kind        %s\n", result.Kind)
	fmt.Fprintf(writer, "visibility  %s\n", result.Visibility)
	if result.OwnerName != "" {
		fmt.Fprintf(writer, "owner       %s (%s)\n", result.OwnerName, result.OwnerKeyID)
	} else {
		fmt.Fprintf(writer, "owner       %s\n", result.OwnerKeyID)
	}
	if result.Visibility != api.VisibilityPrivate {
		fmt.Fprintln(writer, "access      anyone with the URL")
		return
	}
	if result.AllowAllKeys {
		fmt.Fprintln(writer, "access      all authorized keys")
		return
	}
	if len(result.SharedWith) == 0 {
		fmt.Fprintln(writer, "access      owner only (plus admins)")
		return
	}
	for index, key := range result.SharedWith {
		prefix := "access      "
		if index > 0 {
			prefix = "            "
		}
		if key.Name != "" {
			fmt.Fprintf(writer, "%s%s (%s)\n", prefix, key.Name, key.ID)
		} else {
			fmt.Fprintf(writer, "%s%s (revoked)\n", prefix, key.ID)
		}
	}
}

func isNotFoundError(err error) bool {
	var apiErr *client.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

func fileModeForVisibility(visibility string) os.FileMode {
	if visibility == api.VisibilityPrivate {
		return 0o600
	}
	return 0o644
}

func dirModeForVisibility(visibility string) os.FileMode {
	if visibility == api.VisibilityPrivate {
		return 0o700
	}
	return 0o755
}

func safeOutputFileName(name, fallback string) string {
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) {
		return fallback
	}
	for _, character := range name {
		if character == '/' || character == '\\' || unicode.IsControl(character) {
			return fallback
		}
	}
	return name
}

func resolveFileOutputPath(dest, defaultName string, force bool) (string, error) {
	if dest == "" {
		dest = defaultName
	} else if info, err := os.Stat(dest); err == nil && info.IsDir() {
		dest = filepath.Join(dest, defaultName)
	}
	if info, err := os.Stat(dest); err == nil {
		if info.IsDir() {
			return "", fmt.Errorf("%s is a directory", dest)
		}
		if !force {
			return "", fmt.Errorf("%s already exists (use --force to overwrite)", dest)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return dest, nil
}

func streamVerify(dst io.Writer, src io.Reader, expectedSHA256 string) (int64, string, error) {
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(dst, hash), src)
	if err != nil {
		return size, "", err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if expectedSHA256 != "" && digest != expectedSHA256 {
		return size, digest, errors.New("downloaded content does not match expected SHA-256")
	}
	return size, digest, nil
}

func writeStreamAtomically(targetPath string, src io.Reader, expectedSHA256 string, mode os.FileMode) (int64, string, error) {
	directory := filepath.Dir(targetPath)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return 0, "", err
	}
	temporary, err := os.CreateTemp(directory, ".pageup-get-*")
	if err != nil {
		return 0, "", err
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)
	if err := temporary.Chmod(mode); err != nil {
		temporary.Close()
		return 0, "", err
	}
	size, digest, err := streamVerify(temporary, src, expectedSHA256)
	if err != nil {
		temporary.Close()
		return 0, "", err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return 0, "", err
	}
	if err := temporary.Close(); err != nil {
		return 0, "", err
	}
	if err := os.Rename(temporaryName, targetPath); err != nil {
		return 0, "", err
	}
	if err := os.Chmod(targetPath, mode); err != nil {
		return 0, "", err
	}
	return size, digest, nil
}

func extractSiteDirectory(targetDir string, site sitebundle.Site, visibility string, force bool) error {
	if info, err := os.Stat(targetDir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("%s exists and is not a directory", targetDir)
		}
		entries, err := os.ReadDir(targetDir)
		if err != nil {
			return err
		}
		if len(entries) > 0 && !force {
			return fmt.Errorf("directory %s is not empty (use --force to overwrite)", targetDir)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	dirMode := dirModeForVisibility(visibility)
	fileMode := fileModeForVisibility(visibility)
	if err := os.MkdirAll(targetDir, dirMode); err != nil {
		return err
	}
	for relative, contents := range site.Files {
		destination := filepath.Join(targetDir, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(destination), dirMode); err != nil {
			return err
		}
		if err := os.WriteFile(destination, contents, fileMode); err != nil {
			return err
		}
	}
	return nil
}
