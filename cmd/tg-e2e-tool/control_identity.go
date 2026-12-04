package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/igor/telegram-bot-e2e-test-tool/internal/mtproto"
	"github.com/igor/telegram-bot-e2e-test-tool/internal/protocol"
)

type controlSession interface {
	SelfID() int64
	ResolveUserID(context.Context, string) (int64, error)
}

type controlClient interface {
	authorizedClient
	controlIdentity(*mtproto.Session) controlSession
}

type liveControlClient struct {
	*mtproto.Client
}

func (liveControlClient) controlIdentity(session *mtproto.Session) controlSession {
	return session
}

var controlHTTPClient = &http.Client{
	Timeout: controlRequestTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type controlIdentity struct {
	UserID  int64  `json:"user_id"`
	BotID   int64  `json:"bot_id"`
	Binding string `json:"binding"`
}

const controlActionPrefix = "/control/e2e/actions"
const controlBindingHeader = "X-Shelfy-Control-Binding"

type boundControl struct {
	baseURL string
	binding string
}

type verifiedControlRun struct {
	control boundControl
	sources []scenarioSource
}

func readControlIdentity(ctx context.Context, baseURL string) (controlIdentity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		strings.TrimRight(strings.TrimSpace(baseURL), "/")+"/control/e2e/identity", nil)
	if err != nil {
		return controlIdentity{}, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := controlHTTPClient.Do(req)
	if err != nil {
		return controlIdentity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return controlIdentity{}, fmt.Errorf("control identity endpoint returned %s", resp.Status)
	}
	var identity controlIdentity
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&identity); err != nil {
		return controlIdentity{}, fmt.Errorf("decode control identity: %w", err)
	}
	if identity.UserID <= 0 || identity.BotID <= 0 {
		return controlIdentity{}, fmt.Errorf("control identity requires positive user_id and bot_id")
	}
	if strings.TrimSpace(identity.Binding) == "" {
		return controlIdentity{}, fmt.Errorf("control identity is missing its instance binding")
	}
	return identity, nil
}

func bindControlScenarios(ctx context.Context, session controlSession, controlURL, targetChat string, sources []scenarioSource) (verifiedControlRun, error) {
	identity, err := readControlIdentity(ctx, controlURL)
	if err != nil {
		return verifiedControlRun{}, err
	}
	if session.SelfID() != identity.UserID {
		return verifiedControlRun{}, fmt.Errorf("MTProto user does not match the Shelfy control user")
	}
	checkChat := func(chat string) error {
		botID, err := session.ResolveUserID(ctx, chat)
		if err != nil {
			return err
		}
		if botID != identity.BotID {
			return fmt.Errorf("chat %q does not match the Shelfy control bot", chat)
		}
		return nil
	}
	if err := checkChat(targetChat); err != nil {
		return verifiedControlRun{}, err
	}

	bound := make([]scenarioSource, 0, len(sources))
	for _, source := range sources {
		var commands []protocol.Command
		hasTarget := false
		err := source.Read(func(cmd protocol.Command) error {
			if cmd.Action == "send_bot_note" {
				return fmt.Errorf("send_bot_note uses a separate destination and is unsupported in a Shelfy control run")
			}
			if chat := strings.TrimSpace(cmd.Chat); chat != "" {
				if err := checkChat(chat); err != nil {
					return err
				}
				hasTarget = true
			}
			if !hasTarget {
				return fmt.Errorf("command %q has no selected chat", cmd.ID)
			}
			commands = append(commands, cmd)
			return nil
		})
		if err != nil {
			return verifiedControlRun{}, fmt.Errorf("%s: %w", source.ScenarioPath, err)
		}
		bound = append(bound, commandScenarioSource(source.ScenarioPath, source.Prefix, commands))
	}
	if err := ctx.Err(); err != nil {
		return verifiedControlRun{}, err
	}
	return verifiedControlRun{
		control: boundControl{baseURL: strings.TrimRight(strings.TrimSpace(controlURL), "/"), binding: identity.Binding},
		sources: bound,
	}, nil
}
