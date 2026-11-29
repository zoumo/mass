package dws

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"time"
)

func findDWS() (string, error) {
	executable, err := exec.LookPath("dws")
	if err != nil {
		return "", errors.New("cannot find dws on PATH")
	}
	return executable, nil
}

// The profile list is local. Offline state commands can use it without making
// an authenticated DWS request or connecting to Core.
func (c *dwsConfig) resolveProfile(ctx context.Context) error {
	if c.Profile == "" {
		if c.DWS == "" {
			executable, err := findDWS()
			if err != nil {
				return err
			}
			c.DWS = executable
		}
		var profiles struct {
			Current string `json:"currentProfile"`
		}
		if !dwsIdentityJSON(ctx, c.DWS, &profiles, "profile", "list") || profiles.Current == "" {
			return errors.New("cannot resolve DWS currentProfile from profile list")
		}
		c.Profile = profiles.Current
	}
	_, account, err := profileIDs(c.Profile)
	if err != nil {
		return err
	}
	c.AccountID = account
	return nil
}

func (c *dwsConfig) resolveIdentity(ctx context.Context) error {
	executable, err := findDWS()
	if err != nil {
		return err
	}
	c.DWS = executable
	if err := c.resolveProfile(ctx); err != nil {
		return err
	}
	var identity struct {
		Result []struct {
			Employee struct {
				CorpID    string `json:"corpId"`
				AccountID string `json:"userId"`
				SelfID    string `json:"openDingTalkId"`
			} `json:"orgEmployeeModel"`
		} `json:"result"`
	}
	if !dwsIdentityJSON(ctx, c.DWS, &identity, "contact", "user", "get-self", "--profile", c.Profile) || len(identity.Result) != 1 {
		return errors.New("cannot query the selected DWS profile identity")
	}
	employee := identity.Result[0].Employee
	if employee.CorpID+":"+employee.AccountID != c.Profile || !validNativeID(employee.SelfID) {
		return errors.New("DWS profile identity is missing or does not match the selected profile")
	}
	c.SelfID = employee.SelfID
	if c.SelfChat == nil {
		return nil
	}
	var conversation struct {
		Result struct {
			Info struct {
				ID string `json:"openConversationId"`
			} `json:"conversationInfo"`
		} `json:"result"`
	}
	if !dwsIdentityJSON(ctx, c.DWS, &conversation, "chat", "+conversation-info", "--open-dingtalk-id", c.SelfID, "--profile", c.Profile) ||
		!validNativeID(conversation.Result.Info.ID) {
		return errors.New("cannot resolve the DWS selfChat conversation ID for the selected profile")
	}
	for _, group := range c.Groups {
		if group.ConversationID == conversation.Result.Info.ID {
			return errors.New("groups must exclude the DWS selfChat conversation ID")
		}
	}
	selfChat := *c.SelfChat
	selfChat.ConversationID = conversation.Result.Info.ID
	c.SelfChat = &selfChat
	return nil
}

func dwsIdentityJSON(ctx context.Context, executable string, response any, args ...string) bool {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, append(args, "--format", "json")...)
	cmd.WaitDelay = time.Second
	cmd.Env = dwsEnvironment()
	var output limitedOutput
	cmd.Stdout = &output
	return cmd.Run() == nil && !output.truncated && json.Unmarshal([]byte(output.String()), response) == nil
}
