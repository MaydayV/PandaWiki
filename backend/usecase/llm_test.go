package usecase

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeStreamChatModel struct {
	writer *schema.StreamWriter[*schema.Message]
	reader *schema.StreamReader[*schema.Message]
}

func (f *fakeStreamChatModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	return &schema.Message{Content: "ok"}, nil
}

func (f *fakeStreamChatModel) Stream(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return f.reader, nil
}

func (f *fakeStreamChatModel) BindTools(_ []*schema.ToolInfo) error { return nil }

func TestChatWithAgentClosesStreamOnEarlyCallbackError(t *testing.T) {
	reader, writer := schema.Pipe[*schema.Message](1)
	writer.Send(&schema.Message{Content: "chunk-1", ResponseMeta: &schema.ResponseMeta{}}, nil)

	fakeModel := &fakeStreamChatModel{writer: writer, reader: reader}
	u := &LLMUsecase{}
	usage := schema.TokenUsage{}

	sentinel := errors.New("client disconnected")
	err := u.ChatWithAgent(context.Background(), fakeModel, []*schema.Message{schema.UserMessage("hi")}, &usage, func(_ context.Context, _, _ string) error {
		return sentinel
	})
	require.ErrorIs(t, err, sentinel)

	// Because defer resp.Close() closed the reader, sending another chunk must report closed=true.
	closed := writer.Send(&schema.Message{Content: "chunk-2"}, nil)
	assert.True(t, closed, "stream reader must be closed on early exit")
	writer.Close()
}

func TestStreamAggregatedSummaryDoesNotAppendFallbackAfterPartialOutput(t *testing.T) {
	reader, writer := schema.Pipe[*schema.Message](2)
	writer.Send(&schema.Message{Content: "partial-summary", ResponseMeta: &schema.ResponseMeta{}}, nil)
	writer.Send(nil, errors.New("upstream stream broke"))
	writer.Close()

	fakeModel := &fakeStreamChatModel{writer: writer, reader: reader}
	u := &LLMUsecase{
		summaryPromptFn: func(_ context.Context, _ string) (string, error) {
			return "summarize", nil
		},
	}

	var chunks []string
	err := u.streamAggregatedSummary(context.Background(), "kb-1", fakeModel, "Doc", "fallback-joined-text", func(_ context.Context, _, chunk string) error {
		chunks = append(chunks, chunk)
		return nil
	})
	require.Error(t, err)
	assert.Equal(t, []string{"partial-summary"}, chunks)
}

func TestChatWithAgentHandlesNilResponseMeta(t *testing.T) {
	reader, writer := schema.Pipe[*schema.Message](2)
	// ResponseMeta is nil on intermediate chunks for many providers (F23).
	writer.Send(&schema.Message{Content: "hello ", ResponseMeta: nil}, nil)
	writer.Send(&schema.Message{Content: "world", ResponseMeta: nil}, nil)
	writer.Close()

	fakeModel := &fakeStreamChatModel{writer: writer, reader: reader}
	u := &LLMUsecase{}
	usage := schema.TokenUsage{}

	var sb strings.Builder
	err := u.ChatWithAgent(context.Background(), fakeModel, []*schema.Message{schema.UserMessage("hi")}, &usage, func(_ context.Context, _, chunk string) error {
		sb.WriteString(chunk)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, "hello world", sb.String())
}

func TestTruncateRunesPreservesUTF8(t *testing.T) {
	src := strings.Repeat("中文摘要🚀", 150)
	got := truncateRunes(src, 500)
	assert.True(t, utf8.ValidString(got))
	assert.True(t, strings.HasSuffix(got, "..."))
	assert.Equal(t, 503, len([]rune(got)))
}

func TestIsNodeAnswerableForGroupsEnforcesACLDefenseInDepth(t *testing.T) {
	// Deleted node is denied even for open/group callers.
	assert.False(t, isNodeAnswerableForGroups(nil, false, []int{1}))
	// Open node (nil) allows anyone including anonymous empty group slice.
	assert.True(t, isNodeAnswerableForGroups(nil, true, nil))
	assert.True(t, isNodeAnswerableForGroups(nil, true, []int{}))
	// Closed or empty-partial node (non-nil empty) denies everyone.
	assert.False(t, isNodeAnswerableForGroups([]int{}, true, nil))
	assert.False(t, isNodeAnswerableForGroups([]int{}, true, []int{1, 2}))
	// Partial node requires matching positive group ID.
	assert.False(t, isNodeAnswerableForGroups([]int{10, 20}, true, []int{}))
	assert.False(t, isNodeAnswerableForGroups([]int{10, 20}, true, []int{5}))
	assert.True(t, isNodeAnswerableForGroups([]int{10, 20}, true, []int{5, 20}))
}
