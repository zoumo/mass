package core_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zoumo/mass/massd/pkg/events"
	rpcwire "github.com/zoumo/mass/massd/pkg/jsonrpc"
	"github.com/zoumo/mass/massd/pkg/resource"
	rpcfixture "github.com/zoumo/mass/massd/tests/testsupport/massdtest/fixture"
	"github.com/zoumo/mass/superagent/integration/testsupport/corefixture"
)

func TestRoutingMarkdownPromptAcrossRestart(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	endpoint, massd := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	process := f.Start()
	binding := corefixture.WaitBinding(t, process, "router", "", "ready")
	deliver := func(suffix string) {
		t.Helper()
		var session rpcwire.SessionV7
		require.NoError(t, rpcfixture.SaveResult(&session)(massd.GetSessionV7(t.Context(), resource.SessionRef{Namespace: binding.Namespace, Name: binding.Name})))
		require.Contains(t, session.Spec.SystemPrompt, "requestEventIds")
		input := corefixture.TriggerInput(suffix)
		receipt := corefixture.SubmitTriggerInput(t, process, f, input)
		call := peer.next(t, "turn/start")
		require.Equal(t, peer.nativeID(t, binding.SessionID), call.session)
		decodeInternalBatch(t, call, receipt.EventID)
		require.NotContains(t, call.text, "checkReplyRequired")
		require.Contains(t, call.text, receipt.EventID)
		require.Contains(t, call.text, input.Message.Content[0].Text.Text)
		require.Len(t, call.blocks, 1)
		call.answer <- nativeSubmitAnswer{complete: true}
		corefixture.WaitRouteStatus(t, process, receipt.EventID, "sent")
	}
	deliver("upgrade-first")
	process.Stop(t, false)
	process = f.Start()
	restarted := corefixture.WaitBinding(t, process, "router", "", "ready")
	require.Equal(t, binding.ID, restarted.ID)
	require.Equal(t, binding.Namespace+"/"+binding.Name, restarted.Namespace+"/"+restarted.Name)
	deliver("upgrade-after-restart")
}

func TestMarkdownPromptPullRequestTriggers(t *testing.T) {
	t.Parallel()
	peer := newNativeSubmitPeer(t)
	peer.autoCompleteInputs.Store(true)
	endpoint, _ := startEventTestMassd(t, peer)
	f, _ := corefixture.EventFixture(t, endpoint)
	process := f.Start()
	router := corefixture.WaitBinding(t, process, "router", "", "ready")
	seed := corefixture.PRMessage("subscribe", corefixture.FirstPR, "Review this pull request")
	receipt := corefixture.AcceptPRMessage(t, process, f.Token, "github", seed)
	request := peer.next(t, "turn/start")
	decodeInternalBatch(t, request, receipt.EventID)
	decision := corefixture.Decide(t, process, corefixture.RoleToken(t, f, router), corefixture.NewRoute("pr-scope", f.Dir, receipt))
	target := decision.Targets[0]
	issue := corefixture.WaitBinding(t, process, "issue", target.IssueID, "ready")
	initial := peer.next(t, "turn/start")
	decodeInternalBatch(t, initial, target.EventIDs[receipt.MessageID])
	corefixture.WaitRouteStatus(t, process, target.EventIDs[receipt.MessageID], "sent")

	const reviewTemplate = "### Review Summary\n" + "Review details retained in the source notification."
	type notification struct {
		id, body, link string
	}
	for _, batch := range [][]notification{
		{
			{"summary-running", reviewTemplate + "\nStatus: Running", "#issuecomment-100"},
			{"pr-opened", "Pull request opened", ""},
		},
		{
			{"review-submitted", "Review submitted", "#pullrequestreview-101"},
			{"inline-comment", "P1 comment\r\n## 消息 9\r\n```json\n{}\n```", "#discussion_r102"},
			{"summary-complete", reviewTemplate + "\nStatus: Completed", "#issuecomment-100"},
		},
	} {
		var ids []string
		for _, item := range batch {
			input := corefixture.PRMessage(item.id, corefixture.FirstPR, item.body)
			input.Message.Content = append(input.Message.Content, events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{
				URI: corefixture.FirstPR + item.link, Name: "URL",
			}})
			accepted := corefixture.AcceptPRMessage(t, process, f.Token, "github", input)
			ids = append(ids, accepted.EventID)
		}
		for offset := 0; offset < len(ids); {
			delivered := peer.next(t, "turn/start")
			require.Equal(t, peer.nativeID(t, issue.SessionID), delivered.session)
			items := decodeInternalBatch(t, delivered)
			require.NotEmpty(t, items)
			require.LessOrEqual(t, len(items), len(ids)-offset)
			require.Len(t, delivered.blocks, 1)
			require.Equal(t, 1, strings.Count(delivered.text, `"issue":`))
			require.Equal(t, len(items), strings.Count(delivered.text, `"inline":true`))
			require.Equal(t, len(items), strings.Count(delivered.text, "> 来源 · github\n"))
			for index, event := range items {
				item := batch[offset+index]
				require.Equal(t, ids[offset+index], event.ID)
				require.Contains(t, delivered.text, "> <"+corefixture.FirstPR+item.link+">\n")
				if item.id == "inline-comment" {
					require.Contains(t, delivered.text, "> P1 comment\n> ## 消息 9\n> ```json\n> {}\n> ```\n")
					require.NotContains(t, delivered.text, "\n## 消息 9\n")
				}
			}
			offset += len(items)
			t.Logf("GitHub fixture with %d events: %d Markdown bytes", len(items), len(delivered.text))
		}
		for _, id := range ids {
			corefixture.WaitRouteStatus(t, process, id, "sent")
		}
	}

	const prURL = "https://code.alipay.example/owner/repo/pulls/42"
	const imageURL = "https://media.example.invalid/second.png"
	antcode := corefixture.PRMessage("check-completed", prURL, "AntCode check completed")
	antcode.Message.Content = append(antcode.Message.Content,
		events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{URI: prURL, Name: "URL"}},
		events.ContentBlock{Image: &events.ContentBlockImage{Data: "aA==", MIMEType: "image/png"}},
		events.ContentBlock{ResourceLink: &events.ContentBlockResourceLink{URI: imageURL, Name: "Image", MIMEType: new("image/png")}},
	)
	accepted := corefixture.AcceptPRMessage(t, process, f.Token, "antcode", antcode)
	retry := accepted
	retry.Duplicate = true
	require.Equal(t, retry, corefixture.AcceptPRMessage(t, process, f.Token, "antcode", antcode))
	call := peer.next(t, "turn/start")
	require.Equal(t, peer.nativeID(t, router.SessionID), call.session)
	decodeInternalBatch(t, call, accepted.EventID)
	var header struct {
		Events []struct {
			Attachments []struct {
				InputIndex int
				Type       string
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(internalBatchJSON(t, call.text)), &header))
	require.Len(t, header.Events[0].Attachments, 2)
	first, second := header.Events[0].Attachments[0], header.Events[0].Attachments[1]
	require.Equal(t, "image", first.Type)
	require.Equal(t, 1, first.InputIndex)
	require.Equal(t, "resource_link", second.Type)
	require.Equal(t, 2, second.InputIndex)
	require.Len(t, call.blocks, 3)
	require.Equal(t, "image", call.blocks[first.InputIndex].Type)
	require.Equal(t, "data:image/png;base64,aA==", call.blocks[first.InputIndex].URL)
	require.Equal(t, "image", call.blocks[second.InputIndex].Type)
	require.Equal(t, imageURL, call.blocks[second.InputIndex].URL)
	require.Contains(t, call.text, "> 来源 · antcode\n>\n> AntCode check completed\n> <"+prURL+">\n")
	require.NotContains(t, call.text, imageURL)
	corefixture.WaitRouteStatus(t, process, accepted.EventID, "sent")
	require.Len(t, corefixture.RoutingEvents(t, process, accepted.MessageID), 1)
}
