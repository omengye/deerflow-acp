package assets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/omengye/deerflow-acp/go-harness/harness"
)

const outputAlias = harness.OutputAlias

func artifactKey(runID, callID string) string { return runID + "\x00" + callID }

func relativeArtifactPath(cwd, path string) (string, error) {
	rel, ok := harness.OutputRelativePath(cwd, path)
	if !ok {
		return "", invalid("only session output files can be presented")
	}
	return rel, nil
}

// CanPresentLocally is a preflight only. StageArtifacts retains all its own
// checks, including snapshot consistency, at the point of use.
func (s *Store) CanPresentLocally(cwd string, raw json.RawMessage) bool {
	paths, ok := harness.PresentationPaths(raw)
	if s == nil || !ok {
		return false
	}
	root := filepath.Join(cwd, ".deerflow", "outputs")
	for _, path := range paths {
		rel, ok := harness.OrdinaryOutput(cwd, path)
		if !ok {
			return false
		}
		full := filepath.Join(root, rel)
		actual, err := filepath.EvalSymlinks(full)
		if err != nil || !filepath.IsAbs(full) || filepath.Clean(actual) != full {
			return false
		}
		f, err := openWorkspaceFile(root, full)
		if err != nil {
			return false
		}
		stat, err := f.Stat()
		f.Close()
		if err != nil || !stat.Mode().IsRegular() || stat.Size() > s.maxArtifactBytes {
			return false
		}
	}
	return true
}

// StageArtifacts returns stable references but does not register/publish them.
// Runtime's successful tool_end commits them with its receipt and audit event.
func (s *Store) StageArtifacts(ctx context.Context, x harness.Session, runID, callID string, paths []string) (contents []harness.Content, returnErr error) {
	return s.stageArtifacts(ctx, x, runID, callID, paths, nil)
}

func (s *Store) stageArtifacts(ctx context.Context, x harness.Session, runID, callID string, paths []string, owner *ArtifactOwner) (contents []harness.Content, returnErr error) {
	if runID == "" || callID == "" || len(paths) == 0 || len(paths) > 32 {
		return nil, invalid("present_files requires a tool call and 1 to 32 output paths")
	}
	var data []byte
	if err := s.db.QueryRowContext(ctx, `SELECT receipt FROM harness_tool_receipts WHERE run_id=? AND tool_call_id=? AND session_id=? AND state='started'`, runID, callID, x.ID).Scan(&data); err != nil {
		return nil, harness.ErrReceiptConflict
	}
	var receipt harness.ToolReceipt
	if json.Unmarshal(data, &receipt) != nil || receipt.ToolName != "present_files" {
		return nil, harness.ErrReceiptConflict
	}
	p, err := s.begin(x)
	if err != nil {
		return nil, err
	}
	p.owner = owner
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, p.Finish(false))
		}
	}()
	outputRoot := filepath.Join(x.CWD, ".deerflow", "outputs")
	seen := map[string]bool{}
	for _, path := range paths {
		rel, err := relativeArtifactPath(x.CWD, path)
		if err != nil {
			return nil, err
		}
		path = filepath.Join(outputRoot, rel)
		if seen[rel] {
			continue
		}
		seen[rel] = true
		// Pin the outputs directory itself: a workspace symlink must not broaden
		// the presentation boundary to arbitrary files elsewhere in the cwd.
		f, err := openWorkspaceFile(outputRoot, path)
		if err != nil {
			return nil, err
		}
		before, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, err
		}
		if !before.Mode().IsRegular() {
			f.Close()
			return nil, invalid(fmt.Sprintf("artifact %q must be a regular output file", path))
		}
		if before.Size() > s.maxArtifactBytes {
			f.Close()
			return nil, invalid(fmt.Sprintf("artifact %q is %d bytes; exceeds configured limit of %d bytes (%.2f MiB); reduce the file size or increase local_acp.max_artifact_size_mib", path, before.Size(), s.maxArtifactBytes, float64(s.maxArtifactBytes)/(1024*1024)))
		}
		mediaType := mime.TypeByExtension(filepath.Ext(path))
		if mediaType == "" {
			mediaType = "application/octet-stream"
		}
		ref, err := p.snapshot(ctx, f, filepath.Base(path), mediaType, harness.AssetArtifact, s.maxArtifactBytes)
		after, statErr := f.Stat()
		f.Close()
		if err != nil {
			return nil, err
		}
		if statErr != nil {
			return nil, statErr
		}
		if before.Size() != after.Size() || before.ModTime() != after.ModTime() || ref.Size != before.Size() {
			return nil, invalid("artifact changed while being snapshotted")
		}
		p.records[len(p.records)-1].OutputPath = filepath.ToSlash(rel)
		p.Input = append(p.Input, assetContent(ref, "DeerFlow local artifact"))
	}
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		return nil, errors.New("asset store is closing")
	}
	key := artifactKey(runID, callID)
	if s.staged[key] != nil {
		s.mu.Unlock()
		return nil, harness.ErrReceiptConflict
	}
	s.staged[key] = p
	s.mu.Unlock()
	return append([]harness.Content(nil), p.Input...), nil
}

// TakeArtifacts transfers cleanup ownership to the terminal event transaction.
func (s *Store) TakeArtifacts(sessionID, runID, callID string) *Prepared {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := artifactKey(runID, callID)
	p := s.staged[key]
	if p == nil || p.session.ID != sessionID {
		return nil
	}
	delete(s.staged, key)
	return p
}

// StageModelImage pins one provider image until its image_delta event commits.
// A failed run removes any snapshot whose event was never published.
func (s *Store) StageModelImage(ctx context.Context, x harness.Session, runID string, image harness.Content) (content harness.Content, returnErr error) {
	if runID == "" || image.Type != "image" || image.Data == "" || image.URI != "" || image.Asset != nil || image.Text != "" {
		return content, invalid("model image must contain only inline data")
	}
	data, mediaType, err := decodeImage(image.Data, image.MimeType)
	if err != nil {
		return content, err
	}
	p, err := s.begin(x)
	if err != nil {
		return content, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, p.Finish(false))
		}
	}()
	ref, err := p.snapshot(ctx, bytes.NewReader(data), "model-image"+imageExtension(mediaType), mediaType, harness.AssetImage, harness.MaxInputImageBytes)
	if err != nil {
		return content, err
	}
	content = assetContent(ref, "Generated image")
	p.Input = []harness.Content{content}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() {
		return harness.Content{}, errors.New("asset store is closing")
	}
	s.staged[artifactKey(runID, "model:"+ref.ID)] = p
	return content, nil
}

// TakeModelImage transfers a staged image to the event transaction. Matching
// the complete reference prevents an event from publishing a different asset.
func (s *Store) TakeModelImage(sessionID, runID string, content harness.Content) *Prepared {
	if content.Type != "image" || content.Asset == nil || content.Data != "" || content.Text != "" || content.URI != harness.AssetURI(*content.Asset) || content.MimeType != content.Asset.MimeType {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := artifactKey(runID, "model:"+content.Asset.ID)
	p := s.staged[key]
	if p == nil || p.session.ID != sessionID || len(p.Input) != 1 || p.Input[0].Asset == nil || *p.Input[0].Asset != *content.Asset || p.Input[0].Name != content.Name || p.Input[0].Size == nil || content.Size == nil || *p.Input[0].Size != *content.Size || p.Input[0].Description != content.Description {
		return nil
	}
	delete(s.staged, key)
	return p
}

func (p *Prepared) AttachModelImage(ctx context.Context, tx *sql.Tx) error {
	if len(p.refs) != 1 || p.refs[0].Kind != harness.AssetImage {
		return invalid("model image snapshot is invalid")
	}
	return p.attachRecords(ctx, tx)
}

func (p *Prepared) AttachArtifacts(ctx context.Context, tx *sql.Tx, runID, callID string) error {
	if p.owner != nil {
		if p.owner.Scope.MemberID != runID || p.owner.Scope.SessionID != p.session.ID || p.owner.ToolCallID != callID {
			return harness.ErrReceiptConflict
		}
		if err := CheckArtifactOwner(ctx, tx, *p.owner, true); err != nil {
			return err
		}
	}
	if err := p.attachRecords(ctx, tx); err != nil {
		return err
	}
	for _, ref := range p.refs {
		if ref.Kind != harness.AssetArtifact {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO harness_artifacts(session_id,run_id,tool_call_id,asset_id) VALUES(?,?,?,?)`, p.session.ID, runID, callID, ref.ID); err != nil {
			return err
		}
		if p.owner != nil {
			o := p.owner
			if _, err := tx.ExecContext(ctx, `INSERT INTO harness_artifact_owners(asset_id,session_id,run_id,tool_call_id,root_id,root_session_id,node_id,attempt_id,fence,invocation_id,role_attempt_id) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, ref.ID, p.session.ID, runID, callID, o.Scope.RootBudgetID, o.RootSessionID, o.NodeID(), o.Scope.AttemptID, o.Scope.Fence, o.InvocationID, o.RoleAttemptID); err != nil {
				return err
			}
		}
	}
	return nil
}

// ToolImages reports that the prepared snapshots came from an inline tool
// result. Its text and ordering are already represented in the event.
func (p *Prepared) ToolImages() bool { return p.toolImages }

// ValidateToolContent prevents a staged snapshot from being committed under a
// terminal event that omits or changes the reference returned to Eino.
func (p *Prepared) ValidateToolContent(content []harness.Content) error {
	if !p.toolImages {
		return nil
	}
	seen := make(map[string]bool, len(p.refs))
	for _, c := range content {
		if c.Asset == nil {
			continue
		}
		for _, ref := range p.refs {
			if c.Type == "image" && c.Data == "" && *c.Asset == ref && c.URI == harness.AssetURI(ref) && c.MimeType == ref.MimeType {
				if seen[ref.ID] {
					return invalid("duplicate staged tool image")
				}
				seen[ref.ID] = true
			}
		}
	}
	if len(seen) != len(p.refs) {
		return invalid("terminal tool result lost a staged image")
	}
	return nil
}

// StageToolImages imports bounded inline images produced by an enhanced tool.
// The terminal tool_end transaction owns publication and rollback.
func (s *Store) StageToolImages(ctx context.Context, x harness.Session, runID, callID string, images []harness.Content) (contents []harness.Content, returnErr error) {
	if runID == "" || callID == "" || len(images) == 0 || len(images) > harness.MaxInputImagesPerTurn {
		return nil, invalid("tool image batch must contain 1 to 8 images")
	}
	var receiptData []byte
	if err := s.db.QueryRowContext(ctx, `SELECT receipt FROM harness_tool_receipts WHERE run_id=? AND tool_call_id=? AND session_id=? AND state='started'`, runID, callID, x.ID).Scan(&receiptData); err != nil {
		return nil, harness.ErrReceiptConflict
	}
	var receipt harness.ToolReceipt
	if json.Unmarshal(receiptData, &receipt) != nil {
		return nil, harness.ErrReceiptConflict
	}
	// A stream may deliver images in several chunks. Serialize staging with
	// terminal TakeArtifacts and Close so no snapshot is published half-built.
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing.Load() {
		return nil, errors.New("asset store is closing")
	}
	key := artifactKey(runID, callID)
	p := s.staged[key]
	created := p == nil
	if created {
		var err error
		p, err = s.begin(x)
		if err != nil {
			return nil, err
		}
		p.toolImages = true
		defer func() {
			if returnErr != nil {
				returnErr = errors.Join(returnErr, p.Finish(false))
			}
		}()
	} else if !p.toolImages || p.session.ID != x.ID {
		return nil, harness.ErrReceiptConflict
	}
	if len(p.refs)+len(images) > harness.MaxInputImagesPerTurn {
		return nil, invalid("tool image stream exceeds 8 images")
	}
	var total int64
	for _, ref := range p.refs {
		total += ref.Size
	}
	contents = make([]harness.Content, 0, len(images))
	for _, c := range images {
		if c.Type != "image" || c.Asset != nil || c.URI != "" || c.Text != "" {
			return nil, invalid("tool image must contain only inline data")
		}
		data, mediaType, err := decodeImage(c.Data, c.MimeType)
		if err != nil {
			return nil, err
		}
		total += int64(len(data))
		if total > harness.MaxInputImageTotalBytes {
			return nil, invalid("tool image batch exceeds 40 MiB")
		}
		name := safeName(c.Name, "tool-image-"+strconv.Itoa(len(p.refs)+1)+imageExtension(mediaType))
		ref, err := p.snapshot(ctx, bytes.NewReader(data), name, mediaType, harness.AssetImage, harness.MaxInputImageBytes)
		if err != nil {
			return nil, err
		}
		item := assetContent(ref, "Tool image")
		p.Input = append(p.Input, item)
		contents = append(contents, item)
	}
	if created {
		s.staged[key] = p
	}
	return contents, nil
}

// StageImage snapshots a workspace image for a view_image tool call. Its bytes
// become resolvable only when runtime commits the successful terminal receipt.
func (s *Store) StageImage(ctx context.Context, x harness.Session, runID, callID, path string) (content harness.Content, returnErr error) {
	var data []byte
	if err := s.db.QueryRowContext(ctx, `SELECT receipt FROM harness_tool_receipts WHERE run_id=? AND tool_call_id=? AND session_id=? AND state='started'`, runID, callID, x.ID).Scan(&data); err != nil {
		return content, harness.ErrReceiptConflict
	}
	var receipt harness.ToolReceipt
	if json.Unmarshal(data, &receipt) != nil || receipt.ToolName != "view_image" {
		return content, harness.ErrReceiptConflict
	}
	p, err := s.begin(x)
	if err != nil {
		return content, err
	}
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, p.Finish(false))
		}
	}()
	if strings.HasPrefix(path, outputAlias) {
		path = filepath.Join(x.CWD, ".deerflow", "outputs", filepath.FromSlash(strings.TrimPrefix(path, outputAlias)))
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(x.CWD, path)
	}
	f, err := openWorkspaceFile(x.CWD, path)
	if err != nil {
		return content, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return content, err
	}
	if !before.Mode().IsRegular() || before.Size() > harness.MaxInputImageBytes {
		return content, invalid("image must be a regular workspace file at most 20 MiB")
	}
	data, err = io.ReadAll(&contextReader{ctx: ctx, reader: io.LimitReader(f, harness.MaxInputImageBytes+1)})
	if err != nil {
		return content, err
	}
	after, err := f.Stat()
	if err != nil {
		return content, err
	}
	if before.Size() != after.Size() || before.ModTime() != after.ModTime() || int64(len(data)) != before.Size() {
		return content, invalid("image changed while being snapshotted")
	}
	mediaType, err := validateImage(data, "")
	if err != nil {
		return content, err
	}
	ref, err := p.snapshot(ctx, bytes.NewReader(data), filepath.Base(path), mediaType, harness.AssetImage, harness.MaxInputImageBytes)
	if err != nil {
		return content, err
	}
	content = assetContent(ref, "Workspace image")
	p.Input = []harness.Content{content}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := artifactKey(runID, callID)
	if s.closing.Load() || s.staged[key] != nil {
		return harness.Content{}, harness.ErrReceiptConflict
	}
	s.staged[key] = p
	return content, nil
}

func (s *Store) AbortRun(runID string) error {
	s.mu.Lock()
	var pending []*Prepared
	for key, p := range s.staged {
		if strings.HasPrefix(key, runID+"\x00") {
			pending = append(pending, p)
			delete(s.staged, key)
		}
	}
	s.mu.Unlock()
	var err error
	for _, p := range pending {
		err = errors.Join(err, p.Finish(false))
	}
	return err
}

func (s *Store) ListArtifacts(ctx context.Context, sessionID string) ([]harness.Content, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT a.metadata FROM harness_assets a JOIN (
 SELECT asset_id FROM harness_artifacts WHERE session_id=?
 UNION SELECT asset_id FROM harness_history_artifacts WHERE session_id=?
) r ON a.id=r.asset_id WHERE a.session_id=? ORDER BY a.rowid`, sessionID, sessionID, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make([]harness.Content, 0)
	for rows.Next() {
		var data []byte
		var ref harness.AssetRef
		if err = rows.Scan(&data); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(data, &ref); err != nil {
			return nil, err
		}
		result = append(result, assetContent(ref, "DeerFlow local artifact"))
	}
	return result, rows.Err()
}
