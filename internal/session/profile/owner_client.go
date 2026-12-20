package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/andrewmccall/sproozi/internal/agentprofile"
)

// CallOwner shares the fixed verified origin and private credential with the
// remote work catalogue. It cannot select a different origin or arbitrary path.
func (c *Client) CallOwner(ctx context.Context, action string, input, output any) error {
	switch action {
	case "run", "info", "list", "begin", "claim", "cancel", "recover", "stop", "resume", "remove",
		ActionRemoteOn, ActionRemoteWait, ActionRemoteOff, ActionRemoteUndo:
	default:
		return errors.New("profile: unsupported owner action")
	}
	limit := metadataLimit
	if action == "run" {
		// A submission carries the caller's profile and, from the home
		// principal, may carry an uploaded workspace up to the checkpoint limit.
		limit += agentprofile.EncodedArchiveBytes + (c.maxCheckpoint+2)/3*4
	}
	b, err := json.Marshal(input)
	if err != nil || int64(len(b)) > limit {
		return errors.New("profile: owner request exceeds bound")
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/work/"+action, bytes.NewReader(b))
	if err != nil {
		return err
	}
	r.Header.Set(headerAuthorization, bearerPrefix+c.token)
	r.Header.Set(headerContentType, jsonMedia)
	r.Header.Set(knownFieldsHeader, strings.Join(laterFields, ","))
	response, release, err := c.do(r, ownerWait(action))
	if err != nil {
		return fmt.Errorf("%s: %w", OwnerOutcomeMessage(CodeUnavailable),
			&RemoteError{Code: CodeUnavailable, Transport: err})
	}
	defer release()
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, c.maxBody+1))
	if err != nil || int64(len(data)) > c.maxBody {
		return ownerFailure(CodeUnavailable, response.StatusCode)
	}
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error Code `json:"error"`
		}
		if strictDecode(data, &failure) == nil {
			if ownerErrorStatus(failure.Error, response.StatusCode) {
				return ownerFailure(failure.Error, response.StatusCode)
			}
		}
		code := CodeUnavailable
		if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
			code = CodeDenied
		}
		return ownerFailure(code, response.StatusCode)
	}
	if strictDecode(data, output) != nil {
		return ownerFailure(CodeUnavailable, response.StatusCode)
	}
	return nil
}

// ownerWait is how long an owner action may take on the executor: a stop, or
// a recovery that continues one, as long as a placement stop; a cancellation
// as long as an abort. It is zero for a short action.
func ownerWait(action string) time.Duration {
	switch action {
	case "stop", "recover":
		return stopWait
	case "cancel":
		return abortWait
	}
	return 0
}

// OpenOwnerAttachment attaches to an interactive session the remote work
// owner runs: it sends the envelope naming the session, then frames, which
// must be native terminal input frames, and returns the terminal's output
// frames once the owner admits the attachment. The owner finds the session's
// visit itself, so the caller never sends a launch. Closing the returned
// reader ends the attachment; the session keeps running.
func (c *Client) OpenOwnerAttachment(ctx context.Context, id string, frames io.Reader) (io.ReadCloser, error) {
	if frames == nil {
		return nil, errors.New("profile: invalid attachment")
	}
	envelope, err := json.Marshal(struct {
		ID string `json:"id"`
	}{ID: id})
	if err != nil || int64(len(envelope))+1 > metadataLimit {
		return nil, errors.New("profile: invalid attachment envelope")
	}
	envelope = append(envelope, '\n')
	body := &attachmentBody{Reader: io.MultiReader(bytes.NewReader(envelope), newFrameReader(frames))}
	body.closer, _ = frames.(io.Closer)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/work/attach", body)
	if err != nil {
		return nil, err
	}
	req.Header.Set(headerAuthorization, bearerPrefix+c.token)
	req.Header.Set(headerContentType, jsonMedia)
	// An attachment lasts as long as the user stays; the transport still
	// bounds the wait for the owner's answer.
	client := *c.http
	client.Timeout = 0
	resp, err := client.Do(req)
	if err != nil {
		_ = body.Close()
		return nil, fmt.Errorf("%s: %w", OwnerOutcomeMessage(CodeUnavailable),
			&RemoteError{Code: CodeUnavailable, Transport: err})
	}
	if resp.StatusCode != http.StatusOK {
		defer func() { _ = resp.Body.Close(); _ = body.Close() }()
		data, err := io.ReadAll(io.LimitReader(resp.Body, metadataLimit+1))
		var failure struct {
			Error Code `json:"error"`
		}
		if err == nil && int64(len(data)) <= metadataLimit && strictDecode(data, &failure) == nil &&
			ownerErrorStatus(failure.Error, resp.StatusCode) {
			return nil, ownerFailure(failure.Error, resp.StatusCode)
		}
		code := CodeUnavailable
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			code = CodeDenied
		}
		return nil, ownerFailure(code, resp.StatusCode)
	}
	output, write := io.Pipe()
	go func() { _ = write.CloseWithError(CopyTerminalOutput(resp.Body, write)) }()
	return &ownerAttachment{PipeReader: output, response: resp.Body, body: body}, nil
}

// ownerAttachment is an admitted attachment's output; closing it ends both
// directions.
type ownerAttachment struct {
	*io.PipeReader
	response io.Closer
	body     io.Closer
}

func (a *ownerAttachment) Close() error {
	_ = a.response.Close()
	_ = a.body.Close()
	return a.PipeReader.Close()
}

func ownerFailure(code Code, status int) error {
	return fmt.Errorf("%s: %w", OwnerOutcomeMessage(code), &RemoteError{Code: code, Status: status})
}

// OwnerOutcomeMessage is fixed safe guidance, never an upstream error body.
func OwnerOutcomeMessage(code Code) string {
	switch code {
	case CodeInvalid:
		return "Invalid work request; check the session UUID, Project selector and task options"
	case CodeDenied:
		return "Work access denied; check configured credentials and approved repository, Project membership, harness and executor"
	case CodeConflict:
		return "Work intent conflicts with retained state; inspect status and preserve the original operation UUID on retries"
	case CodeExpired:
		return "Work execution expired; inspect retained status before submitting fresh work"
	case CodeUnsupported:
		return "Work continuity is incompatible; check harness support and the retained checkpoint before retrying"
	case CodeSessionsFull:
		return "Cluster executor full: it keeps its maximum number of sessions; remove sessions you no longer need " +
			"with \"sproozi rm ID --cluster\", then retry"
	case CodeRetentionFull:
		return "Cluster executor full: what it keeps, plus the room its unfinished sessions and this request may " +
			"still need, would exceed its retainedBytes; remove sessions you no longer need with " +
			"\"sproozi rm ID --cluster\", stop running ones, or raise retainedBytes, then retry"
	case CodeExecutionsFull:
		return "This session has run its maximum number of executions, so it cannot be resumed again there; " +
			"bring it to this machine with \"sproozi pull ID\", or start new work"
	case CodeOperationsFull:
		return "This session has used its maximum number of stop and resume operations; cancel it, or bring it " +
			"to this machine with \"sproozi pull ID\" once it is stopped"
	case CodeDialogOpen:
		return "The stop was not started: the agent shows a dialog or a question, which only you can end, and a stop " +
			"pauses your input. The session runs on as it was: attach, close the dialog, answer the question or finish the turn, and stop again. " +
			"If you can't, cancel ends the session and discards its work"
	default:
		return "Work owner unavailable; restore connectivity or owner storage, then inspect status and retry with the same operation UUID"
	}
}

// ownerErrorStatus accepts a work outcome; turn_pending is a placement stop's
// answer only, so the owner never uses it, and only the owner answers that
// it is full or that a dialog is open.
func ownerErrorStatus(code Code, status int) bool {
	if OwnerFull(code) {
		return status == http.StatusInsufficientStorage
	}
	if code == CodeDialogOpen {
		return status == http.StatusConflict
	}
	return code != CodeTurnPending && errorResponse(response{Error: code}, status)
}
