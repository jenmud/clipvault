package nest

import (
	"context"
	"regexp"
)

// Watching live is a call between the browser and Google. ClipVault only passes the two
// descriptions on, because Google wants the owner's sign-in for that; no video goes through it.

// StartLive answers a browser's WebRTC offer. The offer must list audio, video and a data channel,
// in that order. Google ends the session after five minutes unless it is extended.
func (c *Client) StartLive(ctx context.Context, cam Camera, offer string) (answer, session string, err error) {
	var r struct {
		Answer  string `json:"answerSdp"`
		Session string `json:"mediaSessionId"`
	}
	err = c.command(ctx, cam.ID, "GenerateWebRtcStream", map[string]any{"offerSdp": offer}, &r)
	return forBrowser(r.Answer), r.Session, err
}

// ExtendLive gives a session five more minutes and returns its id, which may be a new one.
// Battery cameras refuse.
func (c *Client) ExtendLive(ctx context.Context, cam Camera, session string) (string, error) {
	var r struct {
		Session string `json:"mediaSessionId"`
	}
	if err := c.command(ctx, cam.ID, "ExtendWebRtcStream", map[string]any{"mediaSessionId": session}, &r); err != nil {
		return "", err
	}
	if r.Session == "" {
		r.Session = session
	}
	return r.Session, nil
}

// StopLive ends a session.
func (c *Client) StopLive(ctx context.Context, cam Camera, session string) error {
	return c.command(ctx, cam.ID, "StopWebRtcStream", map[string]any{"mediaSessionId": session}, nil)
}

var (
	noFoundation = regexp.MustCompile(`(?m)^a=candidate: `)
	bothWays     = regexp.MustCompile(`(?m)^a=sendrecv(\r?)$`)
)

// forBrowser mends what strict browsers, Firefox above all, reject in Google's answers: addresses
// without their first field, and an offer to listen to a browser that only wants to receive.
func forBrowser(sdp string) string {
	sdp = noFoundation.ReplaceAllString(sdp, "a=candidate:1 ")
	return bothWays.ReplaceAllString(sdp, "a=sendonly$1")
}
