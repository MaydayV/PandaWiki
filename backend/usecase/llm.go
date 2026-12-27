package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	modelkit "github.com/chaitin/ModelKit/v2/usecase"
	"github.com/cloudwego/eino-ext/components/model/deepseek"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/prompt"
	"github.com/cloudwego/eino/schema"
	"github.com/pkoukk/tiktoken-go"
	"github.com/samber/lo"

	"github.com/chaitin/panda-wiki/config"
	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/repo/pg"
	"github.com/chaitin/panda-wiki/store/rag"
	"github.com/chaitin/panda-wiki/utils"
)

type LLMUsecase struct {
	rag              rag.RAGService
	conversationRepo *pg.ConversationRepository
	kbRepo           *pg.KnowledgeBaseRepository
	nodeRepo         *pg.NodeRepository
	modelRepo        *pg.ModelRepository
	promptRepo       *pg.PromptRepo
	config           *config.Config
	logger           *log.Logger
	modelkit         *modelkit.ModelKit
	summaryPromptFn  func(ctx context.Context, kbID string) (string, error)
}

const (
	summaryChunkTokenLimit = 30720 // 30KB tokens per chunk
	summaryMaxChunks       = 4     // max chunks to process for summary
)

const nodeTranslationSystemPrompt = `你是专业文档翻译助手。请将输入文档翻译为目标语言，并严格遵循以下规则：
1. 输出必须是 JSON 对象，且仅包含键 name/content/summary，不允许附加任何解释。
2. 必须保留 Markdown/HTML 结构：标题层级、列表、表格、链接 URL、HTML 标签、代码块、行内代码、占位符变量都不能被破坏。
3. 代码块与行内代码内容不翻译；链接地址、路径、ID、变量名不翻译。
4. 仅翻译自然语言文本，保持原始语义。
5. 若输入字段为空字符串，输出对应字段也必须为空字符串。`

var promptTemplateVariablePattern = regexp.MustCompile(`\{\{([^{}]+)\}\}`)

var promptTemplateVariableWhitelistSet = func() map[string]struct{} {
	set := make(map[string]struct{}, len(domain.PromptTemplateVariableWhitelist))
	for _, variable := range domain.PromptTemplateVariableWhitelist {
		set[variable] = struct{}{}
	}
	return set
}()

func NewLLMUsecase(config *config.Config, rag rag.RAGService, conversationRepo *pg.ConversationRepository, kbRepo *pg.KnowledgeBaseRepository, nodeRepo *pg.NodeRepository, modelRepo *pg.ModelRepository, promptRepo *pg.PromptRepo, logger *log.Logger) *LLMUsecase {
	tiktoken.SetBpeLoader(&utils.Localloader{})
	modelkit := modelkit.NewModelKit(logger.Logger)
	return &LLMUsecase{
		config:           config,
		rag:              rag,
		conversationRepo: conversationRepo,
		kbRepo:           kbRepo,
		nodeRepo:         nodeRepo,
		modelRepo:        modelRepo,
		promptRepo:       promptRepo,
		logger:           logger.WithModule("usecase.llm"),
		modelkit:         modelkit,
	}
}

func (u *LLMUsecase) BuildConversationMessageWithRAG(
	ctx context.Context,
	conversationID string,
	kbID string,
	groupIDs []int,
	systemPrompt string,
) ([]*schema.Message, []*domain.RankedNodeChunks, error) {
	messages := make([]*schema.Message, 0)
	rankedNodes := make([]*domain.RankedNodeChunks, 0)

	msgs, err := u.conversationRepo.GetConversationMessagesByID(ctx, conversationID)
	if err != nil {
		u.logger.Error("get conversation messages failed", log.Error(err))
		return nil, nil, errors.New("get conversation messages failed")
	}
	if len(msgs) > 0 {
		historyMessages := make([]*schema.Message, 0)
		for _, msg := range msgs {
			switch msg.Role {
			case schema.Assistant:
				historyMessages = append(historyMessages, schema.AssistantMessage(msg.Content, nil))
			case schema.User:
				content := u.formatMessageWithImages(msg.Content, msg.ImagePaths)
				historyMessages = append(historyMessages, schema.UserMessage(content))
			default:
				continue
			}
		}
		if len(historyMessages) > 0 {
			question := historyMessages[len(historyMessages)-1].Content
			var rewrittenQuery string
			if systemPrompt == "" {
				if settingPrompt, err := u.promptRepo.GetPromptContent(ctx, kbID); err != nil {
					u.logger.Error("get prompt from settings failed", log.Error(err))
				} else {
					if settingPrompt != "" {
						systemPrompt = settingPrompt
					} else {
						systemPrompt = domain.SystemDefaultPrompt
					}
				}
			}

			template := prompt.FromMessages(schema.GoTemplate,
				schema.SystemMessage(systemPrompt),
				schema.UserMessage(domain.UserQuestionFormatter),
			)
			kb, err := u.kbRepo.GetKnowledgeBaseByID(ctx, kbID)
			if err != nil {
				u.logger.Error("get kb failed", log.Error(err))
				return nil, nil, errors.New("get kb failed")
			}
			rewrittenQuery, rankedNodes, err = u.GetRankNodes(ctx, GetRankNodesRequest{
				DatasetID:           kb.DatasetID,
				Question:            question,
				GroupIDs:            groupIDs,
				SimilarityThreshold: 0.2,
				HistoryMessages:     historyMessages[:len(historyMessages)-1],
			})
			if err != nil {
				u.logger.Error("get rank nodes failed", log.Error(err))
				return nil, nil, errors.New("get rank nodes failed")
			}
			documents := domain.FormatNodeChunks(rankedNodes, kb.AccessSettings.BaseURL)
			u.logger.Debug("documents", log.String("documents", documents))

			formattedMessages, err := template.Format(ctx, map[string]any{
				"CurrentDate": time.Now().Format("2006-01-02"),
				"Question":    rewrittenQuery,
				"Documents":   documents,
			})
			if err != nil {
				u.logger.Error("format messages failed", log.Error(err))
				return nil, nil, errors.New("format messages failed")
			}
			messages = slices.Insert(formattedMessages, 1, historyMessages[:len(historyMessages)-1]...)
		}
	}
	return messages, rankedNodes, nil
}

func (u *LLMUsecase) ChatWithAgent(
	ctx context.Context,
	chatModel model.BaseChatModel,
	messages []*schema.Message,
	usage *schema.TokenUsage,
	onChunk func(ctx context.Context, dataType, chunk string) error,
) error {
	resp, err := chatModel.Stream(ctx, messages)
	if err != nil {
		return fmt.Errorf("stream failed: %w", err)
	}
	defer resp.Close()
	firstReasoning := false
	firstData := false

	for {
		msg, err := resp.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("recv failed: %w", err)
		}
		reasoning, ok := deepseek.GetReasoningContent(msg)
		if ok {
			if !firstReasoning {
				firstReasoning = true
				reasoning = "<think>" + reasoning
			}
			if err := onChunk(ctx, "data", reasoning); err != nil {
				return fmt.Errorf("on chunk reasoning: %w", err)
			}
			continue
		}
		if firstReasoning && !firstData {
			firstData = true
			msg.Content = "</think>\n" + msg.Content
			if err := onChunk(ctx, "data", msg.Content); err != nil {
				return fmt.Errorf("on chunk data: %w", err)
			}
			continue
		}
		if err := onChunk(ctx, "data", msg.Content); err != nil {
			return fmt.Errorf("on chunk data: %w", err)
		}

		// set to usage (guard nil ResponseMeta to prevent panic, F23)
		if usage != nil && msg != nil && msg.ResponseMeta != nil && msg.ResponseMeta.Usage != nil {
			*usage = *msg.ResponseMeta.Usage
		}
	}

	return nil
}

func (u *LLMUsecase) Generate(
	ctx context.Context,
	chatModel model.BaseChatModel,
	messages []*schema.Message,
) (string, error) {
	resp, err := chatModel.Generate(ctx, messages)
	if err != nil {
		return "", fmt.Errorf("generate failed: %w", err)
	}
	return resp.Content, nil
}

func (u *LLMUsecase) SummaryNode(ctx context.Context, kbID string, model *domain.Model, name, content string) (string, error) {
	modelkitModel, err := model.ToModelkitModel()
	if err != nil {
		return "", err
	}
	chatModel, err := u.modelkit.GetChatModel(ctx, modelkitModel)
	if err != nil {
		return "", err
	}

	chunks, err := u.SplitByTokenLimit(content, summaryChunkTokenLimit)
	if err != nil {
		return "", err
	}
	if len(chunks) > summaryMaxChunks {
		u.logger.Debug("trim summary chunks for large document", log.String("node", name), log.Int("original_chunks", len(chunks)), log.Int("used_chunks", summaryMaxChunks))
		chunks = chunks[:summaryMaxChunks]
	}

	summaries := make([]string, 0, len(chunks))
	for idx, chunk := range chunks {
		summary, err := u.requestSummary(ctx, kbID, chatModel, name, chunk)
		if err != nil {
			u.logger.Error("Failed to generate summary for chunk", log.Int("chunk_index", idx), log.Error(err))
			return "", fmt.Errorf("generate summary for chunk %d failed: %w", idx, err)
		}
		if summary == "" {
			u.logger.Warn("Empty summary returned for chunk", log.Int("chunk_index", idx))
			return "", fmt.Errorf("empty summary returned for chunk %d", idx)
		}
		summaries = append(summaries, summary)
	}

	if len(summaries) == 1 {
		return summaries[0], nil
	}

	// Join all summaries and generate final summary
	joined := strings.Join(summaries, "\n\n")
	finalSummary, err := u.requestSummary(ctx, kbID, chatModel, name, joined)
	if err != nil {
		u.logger.Error("Failed to generate final summary, using aggregated summaries", log.Error(err))
		// Fallback: return rune-safe truncated aggregated summaries (F22)
		return truncateRunes(joined, 500), nil
	}
	return finalSummary, nil
}

func truncateRunes(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func (u *LLMUsecase) TranslateNode(ctx context.Context, model *domain.Model, sourceLanguage, targetLanguage, name, content, summary string) (*domain.NodeTranslationContent, error) {
	modelkitModel, err := model.ToModelkitModel()
	if err != nil {
		return nil, err
	}
	chatModel, err := u.modelkit.GetChatModel(ctx, modelkitModel)
	if err != nil {
		return nil, err
	}

	payload, err := json.Marshal(map[string]string{
		"source_language": sourceLanguage,
		"target_language": targetLanguage,
		"name":            name,
		"content":         content,
		"summary":         summary,
	})
	if err != nil {
		return nil, err
	}

	result, err := u.Generate(ctx, chatModel, []*schema.Message{
		{
			Role:    "system",
			Content: nodeTranslationSystemPrompt,
		},
		{
			Role:    "user",
			Content: string(payload),
		},
	})
	if err != nil {
		return nil, err
	}

	normalized := strings.TrimSpace(u.trimThinking(result))
	normalized = trimJSONCodeFence(normalized)

	var translated domain.NodeTranslationContent
	if err := json.Unmarshal([]byte(normalized), &translated); err != nil {
		jsonPayload, extractErr := extractJSONObject(normalized)
		if extractErr != nil {
			return nil, fmt.Errorf("parse translation result failed: %w", err)
		}
		if err := json.Unmarshal([]byte(jsonPayload), &translated); err != nil {
			return nil, fmt.Errorf("parse translation result failed: %w", err)
		}
	}
	if name != "" && strings.TrimSpace(translated.Name) == "" {
		translated.Name = name
	}
	if content != "" && strings.TrimSpace(translated.Content) == "" {
		translated.Content = content
	}
	if summary != "" && strings.TrimSpace(translated.Summary) == "" {
		translated.Summary = summary
	}
	return &translated, nil
}

func (u *LLMUsecase) GetPromptSettings(ctx context.Context, kbID string) (*domain.Prompt, error) {
	promptSetting, found, err := u.promptRepo.GetPromptSettings(ctx, kbID)
	if err != nil {
		return nil, err
	}

	if !found {
		return &domain.Prompt{
			Content:        domain.SystemDefaultPrompt,
			SummaryContent: domain.SystemDefaultSummaryPrompt,
		}, nil
	}

	if strings.TrimSpace(promptSetting.Content) == "" {
		promptSetting.Content = domain.SystemDefaultPrompt
	}
	if strings.TrimSpace(promptSetting.SummaryContent) == "" {
		promptSetting.SummaryContent = domain.SystemDefaultSummaryPrompt
	}

	return &domain.Prompt{
		Content:        promptSetting.Content,
		SummaryContent: promptSetting.SummaryContent,
	}, nil
}

func (u *LLMUsecase) GetPromptVersionList(ctx context.Context, req *domain.PromptVersionListReq) ([]*domain.PromptVersionListItem, error) {
	versions, err := u.promptRepo.GetPromptVersionList(ctx, req.KBID)
	if err != nil {
		return nil, err
	}

	items := make([]*domain.PromptVersionListItem, 0, len(versions))
	for _, version := range versions {
		items = append(items, &domain.PromptVersionListItem{
			ID:             version.ID,
			Version:        version.Version,
			OperatorUserID: version.OperatorUserID,
			CreatedAt:      version.CreatedAt,
		})
	}

	return items, nil
}

func (u *LLMUsecase) GetPromptVersionDetail(ctx context.Context, req *domain.PromptVersionDetailReq) (*domain.PromptVersionDetail, error) {
	version, err := u.promptRepo.GetPromptVersionDetail(ctx, req.KBID, req.Version)
	if err != nil {
		return nil, err
	}
	if version == nil {
		return nil, domain.ErrPromptVersionNotFound
	}

	return &domain.PromptVersionDetail{
		ID:             version.ID,
		Version:        version.Version,
		Content:        version.Content,
		SummaryContent: version.SummaryContent,
		OperatorUserID: version.OperatorUserID,
		CreatedAt:      version.CreatedAt,
	}, nil
}

func (u *LLMUsecase) UpdatePromptSettings(ctx context.Context, req *domain.UpdatePromptReq, operatorUserID string) (*domain.Prompt, error) {
	promptSetting, _, err := u.promptRepo.GetPromptSettings(ctx, req.KBID)
	if err != nil {
		return nil, err
	}

	if req.Content != nil {
		if err := u.validatePromptTemplateVariables(*req.Content); err != nil {
			return nil, err
		}
		promptSetting.Content = *req.Content
	}
	if req.SummaryContent != nil {
		if err := u.validatePromptTemplateVariables(*req.SummaryContent); err != nil {
			return nil, err
		}
		promptSetting.SummaryContent = *req.SummaryContent
	}
	if strings.TrimSpace(promptSetting.Content) == "" {
		promptSetting.Content = domain.SystemDefaultPrompt
	}
	if strings.TrimSpace(promptSetting.SummaryContent) == "" {
		promptSetting.SummaryContent = domain.SystemDefaultSummaryPrompt
	}

	if _, err := u.promptRepo.UpsertPromptWithVersion(ctx, req.KBID, promptSetting.Content, promptSetting.SummaryContent, operatorUserID); err != nil {
		return nil, err
	}

	return u.GetPromptSettings(ctx, req.KBID)
}

func (u *LLMUsecase) RollbackPromptVersion(ctx context.Context, req *domain.RollbackPromptVersionReq, operatorUserID string) (*domain.RollbackPromptVersionResp, error) {
	version, err := u.promptRepo.GetPromptVersionDetail(ctx, req.KBID, req.Version)
	if err != nil {
		return nil, err
	}
	if version == nil {
		return nil, domain.ErrPromptVersionNotFound
	}

	newVersion, err := u.promptRepo.UpsertPromptWithVersion(ctx, req.KBID, version.Content, version.SummaryContent, operatorUserID)
	if err != nil {
		return nil, err
	}

	return &domain.RollbackPromptVersionResp{
		Version: newVersion,
		Prompt: &domain.Prompt{
			Content:        version.Content,
			SummaryContent: version.SummaryContent,
		},
	}, nil
}

func (u *LLMUsecase) validatePromptTemplateVariables(content string) error {
	if !strings.Contains(content, "{{") {
		return nil
	}

	allowed := formatPromptTemplateVariables(domain.PromptTemplateVariableWhitelist)
	if strings.Count(content, "{{") != strings.Count(content, "}}") {
		return fmt.Errorf("%w: malformed template variable syntax, allowed variables: %s", domain.ErrInvalidPromptTemplateVariable, allowed)
	}

	matches := promptTemplateVariablePattern.FindAllStringSubmatch(content, -1)
	if len(matches) == 0 {
		return fmt.Errorf("%w: malformed template variable syntax, allowed variables: %s", domain.ErrInvalidPromptTemplateVariable, allowed)
	}

	invalidMap := make(map[string]struct{})
	for _, match := range matches {
		expr := strings.TrimSpace(match[1])
		if _, ok := promptTemplateVariableWhitelistSet[expr]; ok {
			continue
		}
		invalidMap[expr] = struct{}{}
	}
	if len(invalidMap) == 0 {
		return nil
	}

	invalid := lo.Keys(invalidMap)
	slices.Sort(invalid)
	return fmt.Errorf(
		"%w: unsupported template variable(s): %s, allowed variables: %s",
		domain.ErrInvalidPromptTemplateVariable,
		formatPromptTemplateVariables(invalid),
		allowed,
	)
}

func formatPromptTemplateVariables(variables []string) string {
	formatted := make([]string, 0, len(variables))
	for _, variable := range variables {
		formatted = append(formatted, "{{"+variable+"}}")
	}
	return strings.Join(formatted, ", ")
}

func trimJSONCodeFence(content string) string {
	trimmed := strings.TrimSpace(content)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}

	trimmed = strings.TrimPrefix(trimmed, "```json")
	trimmed = strings.TrimPrefix(trimmed, "```JSON")
	trimmed = strings.TrimPrefix(trimmed, "```")
	trimmed = strings.TrimSpace(trimmed)

	if idx := strings.LastIndex(trimmed, "```"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	return strings.TrimSpace(trimmed)
}

func extractJSONObject(content string) (string, error) {
	start := strings.Index(content, "{")
	end := strings.LastIndex(content, "}")
	if start < 0 || end < 0 || end <= start {
		return "", fmt.Errorf("json object not found")
	}
	return strings.TrimSpace(content[start : end+1]), nil
}

func (u *LLMUsecase) trimThinking(summary string) string {
	if !strings.HasPrefix(summary, "<think>") {
		return summary
	}
	endIndex := strings.Index(summary, "</think>")
	if endIndex == -1 {
		return summary
	}
	return strings.TrimSpace(summary[endIndex+len("</think>"):])
}

func (u *LLMUsecase) requestSummary(ctx context.Context, kbID string, chatModel model.BaseChatModel, name, content string) (string, error) {
	summaryPrompt, err := u.promptRepo.GetSummaryPrompt(ctx, kbID)
	if err != nil {
		return "", err
	}

	summary, err := u.Generate(ctx, chatModel, []*schema.Message{
		{
			Role:    "system",
			Content: summaryPrompt,
		},
		{
			Role:    "user",
			Content: fmt.Sprintf("文档名称：%s\n文档内容：%s", name, content),
		},
	})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(u.trimThinking(summary)), nil
}

func (u *LLMUsecase) SplitByTokenLimit(text string, maxTokens int) ([]string, error) {
	if maxTokens <= 0 {
		return nil, fmt.Errorf("maxTokens must be greater than 0")
	}
	encoding, err := tiktoken.GetEncoding("cl100k_base")
	if err != nil {
		return nil, fmt.Errorf("failed to get encoding: %w", err)
	}
	tokens := encoding.Encode(text, nil, nil)
	if len(tokens) <= maxTokens {
		return []string{text}, nil
	}

	// 预先计算需要的片段数量并分配空间
	numChunks := (len(tokens) + maxTokens - 1) / maxTokens // 向上取整
	result := make([]string, 0, numChunks)

	for i := 0; i < len(tokens); i += maxTokens {
		end := i + maxTokens
		if end > len(tokens) {
			end = len(tokens)
		}

		chunk := tokens[i:end]
		decodedChunk := encoding.Decode(chunk)
		result = append(result, decodedChunk)
	}

	return result, nil
}

type GetRankNodesRequest struct {
	DatasetID           string
	Question            string
	Lang                string
	GroupIDs            []int
	SimilarityThreshold float64
	HistoryMessages     []*schema.Message
	MaxChunksPerDoc     int
}

func (u *LLMUsecase) GetRankNodes(ctx context.Context, req GetRankNodesRequest) (string, []*domain.RankedNodeChunks, error) {
	var rankedNodes []*domain.RankedNodeChunks
	queryLang := strings.TrimSpace(req.Lang)
	if queryLang == "" {
		queryLang = utils.RequestLanguageFromContext(ctx)
	}
	// retrieve related document chunks via pgvector hybrid RAG
	rewrittenQuery, records, err := u.rag.QueryRecords(ctx, &rag.QueryRecordsRequest{
		DatasetID:           req.DatasetID,
		Query:               req.Question,
		Lang:                queryLang,
		GroupIDs:            req.GroupIDs,
		SimilarityThreshold: req.SimilarityThreshold,
		HistoryMsgs:         req.HistoryMessages,
		MaxChunksPerDoc:     req.MaxChunksPerDoc,
	})
	if err != nil {
		return "", nil, fmt.Errorf("query RAG records failed: %w", err)
	}
	u.logger.Info("retrieved related document chunks", log.Any("record_count", len(records)))
	rankedNodesMap := make(map[string]*domain.RankedNodeChunks)
	// get raw node by doc_id
	if len(records) > 0 {
		docIDs := lo.Uniq(lo.Map(records, func(item *domain.NodeContentChunk, _ int) string {
			return item.DocID
		}))
		u.logger.Info("node chunk doc ids", log.Any("docIDs", docIDs))
		docIDNode, err := u.nodeRepo.GetNodeReleasesWithPathsByDocIDs(ctx, docIDs)
		if err != nil {
			return "", nil, fmt.Errorf("get nodes by ids failed: %w", err)
		}
		// 检索返回前二次复核节点最新 answerable 与访问组权限（R2-F1 + G1）：
		// 防止历史存量分片或异步权限更新窗口导致已关闭/收紧权限的文档泄漏到问答上下文。
		matchedNodeIDs := make([]string, 0, len(docIDNode))
		for _, item := range docIDNode {
			if item != nil && item.NodeID != "" {
				matchedNodeIDs = append(matchedNodeIDs, item.NodeID)
			}
		}
		matchedNodeIDs = lo.Uniq(matchedNodeIDs)
		nodeACLMap, err := u.nodeRepo.GetNodeAnswerableGroupIDsMap(ctx, matchedNodeIDs)
		if err != nil {
			return "", nil, fmt.Errorf("verify node answerable acl failed: %w", err)
		}
		u.logger.Info("get node release by doc ids", log.Any("docIDNode", lo.Keys(docIDNode)))
		for _, record := range records {
			if nodeChunk, ok := rankedNodesMap[record.DocID]; !ok {
				if docNode, ok := docIDNode[record.DocID]; ok {
					allowedGroups, exists := nodeACLMap[docNode.NodeID]
					if !isNodeAnswerableForGroups(allowedGroups, exists, req.GroupIDs) {
						continue
					}
					rankNodeChunk := &domain.RankedNodeChunks{
						NodeID:        docNode.NodeID,
						NodeName:      docNode.Name,
						NodeSummary:   docNode.Meta.Summary,
						NodeEmoji:     docNode.Meta.Emoji,
						NodePathNames: docNode.PathNames,
						Chunks:        []*domain.NodeContentChunk{record},
					}
					rankedNodes = append(rankedNodes, rankNodeChunk)
					rankedNodesMap[record.DocID] = rankNodeChunk
				}
			} else {
				nodeChunk.Chunks = append(nodeChunk.Chunks, record)
			}
		}
	}
	return rewrittenQuery, rankedNodes, nil
}

// isNodeAnswerableForGroups 复核节点最新 answerable 权限与请求用户组是否匹配（R2-F1 + G1）：
// 节点已删除(!exists) 或 closed/无组 partial(non-nil empty) 均拒绝；open(nil) 允许；partial 需与用户正整数访问组有交集。
func isNodeAnswerableForGroups(allowedGroups []int, exists bool, userGroups []int) bool {
	if !exists {
		return false
	}
	if allowedGroups == nil {
		return true
	}
	if len(allowedGroups) == 0 {
		return false
	}
	allowedSet := make(map[int]struct{}, len(allowedGroups))
	for _, g := range allowedGroups {
		if g > 0 {
			allowedSet[g] = struct{}{}
		}
	}
	for _, ug := range userGroups {
		if ug > 0 {
			if _, ok := allowedSet[ug]; ok {
				return true
			}
		}
	}
	return false
}

// formatMessageWithImages converts image paths to markdown format and appends to message
func (u *LLMUsecase) formatMessageWithImages(message string, imagePaths []string) string {
	if len(imagePaths) == 0 {
		return message
	}
	var builder strings.Builder
	builder.WriteString(message)
	for _, path := range imagePaths {
		builder.WriteString("\n")
		fmt.Fprintf(&builder, "![](%s)", path)
	}
	return builder.String()
}

func (u *LLMUsecase) StreamSummaryNode(
	ctx context.Context,
	kbID string,
	model *domain.Model,
	name, content string,
	onChunk func(ctx context.Context, dataType, chunk string) error,
) error {
	modelkitModel, err := model.ToModelkitModel()
	if err != nil {
		return err
	}
	chatModel, err := u.modelkit.GetChatModel(ctx, modelkitModel)
	if err != nil {
		return err
	}

	chunks, err := u.SplitByTokenLimit(content, summaryChunkTokenLimit)
	if err != nil {
		return err
	}
	if len(chunks) > summaryMaxChunks {
		u.logger.Debug("trim summary chunks for large document", log.String("node", name), log.Int("original_chunks", len(chunks)), log.Int("used_chunks", summaryMaxChunks))
		chunks = chunks[:summaryMaxChunks]
	}

	if len(chunks) == 1 {
		return u.streamSummary(ctx, kbID, chatModel, name, chunks[0], onChunk)
	}

	summaries := make([]string, 0, len(chunks))
	for idx, chunk := range chunks {
		summary, summaryErr := u.requestSummary(ctx, kbID, chatModel, name, chunk)
		if summaryErr != nil {
			u.logger.Error("Failed to generate summary for chunk", log.Int("chunk_index", idx), log.Error(summaryErr))
			return fmt.Errorf("generate summary for chunk %d failed: %w", idx, summaryErr)
		}
		if summary == "" {
			u.logger.Warn("Empty summary returned for chunk", log.Int("chunk_index", idx))
			return fmt.Errorf("empty summary returned for chunk %d", idx)
		}
		summaries = append(summaries, summary)
	}

	if len(summaries) == 1 {
		if err := onChunk(ctx, "data", summaries[0]); err != nil {
			return fmt.Errorf("on chunk data: %w", err)
		}
		return nil
	}

	joined := strings.Join(summaries, "\n\n")
	return u.streamAggregatedSummary(ctx, kbID, chatModel, name, joined, onChunk)
}

func (u *LLMUsecase) streamAggregatedSummary(
	ctx context.Context,
	kbID string,
	chatModel model.BaseChatModel,
	name, joined string,
	onChunk func(ctx context.Context, dataType, chunk string) error,
) error {
	emitted := false
	wrappedOnChunk := func(ctx context.Context, dataType, chunk string) error {
		if dataType == "data" && chunk != "" {
			emitted = true
		}
		return onChunk(ctx, dataType, chunk)
	}
	if err := u.streamSummary(ctx, kbID, chatModel, name, joined, wrappedOnChunk); err != nil {
		// 若已向前端输出过正文片段，再拼接降级文案会污染已流式输出内容，应直接报错中止。
		if emitted {
			return fmt.Errorf("stream final summary interrupted after partial output: %w", err)
		}
		if u.logger != nil {
			u.logger.Error("Failed to generate final summary, using aggregated summaries", log.Error(err))
		}
		fallback := truncateRunes(joined, 500)
		if chunkErr := onChunk(ctx, "data", fallback); chunkErr != nil {
			return fmt.Errorf("on chunk data: %w", chunkErr)
		}
	}
	return nil
}

func (u *LLMUsecase) streamSummary(
	ctx context.Context,
	kbID string,
	chatModel model.BaseChatModel,
	name, content string,
	onChunk func(ctx context.Context, dataType, chunk string) error,
) error {
	var summaryPrompt string
	var err error
	if u.summaryPromptFn != nil {
		summaryPrompt, err = u.summaryPromptFn(ctx, kbID)
	} else {
		summaryPrompt, err = u.promptRepo.GetSummaryPrompt(ctx, kbID)
	}
	if err != nil {
		return err
	}

	usage := schema.TokenUsage{}
	filter := newThinkingStreamFilter()
	return u.ChatWithAgent(ctx, chatModel, []*schema.Message{
		{
			Role:    "system",
			Content: summaryPrompt,
		},
		{
			Role:    "user",
			Content: fmt.Sprintf("文档名称：%s\n文档内容：%s", name, content),
		},
	}, &usage, func(ctx context.Context, dataType, chunk string) error {
		if dataType != "data" {
			return onChunk(ctx, dataType, chunk)
		}
		cleaned := filter.Append(chunk)
		if cleaned == "" {
			return nil
		}
		return onChunk(ctx, dataType, cleaned)
	})
}

type thinkingStreamFilter struct {
	buffer strings.Builder
	done   bool
}

func newThinkingStreamFilter() *thinkingStreamFilter {
	return &thinkingStreamFilter{}
}

func (f *thinkingStreamFilter) Append(chunk string) string {
	if f.done {
		return chunk
	}
	f.buffer.WriteString(chunk)
	text := f.buffer.String()

	// Check for thinking tags
	startIdx := strings.Index(text, "<think>")
	if startIdx == -1 {
		// No thinking tag found, this is regular content
		f.done = true
		return text
	}

	endIdx := strings.Index(text, "</think>")
	if endIdx == -1 {
		// Still inside thinking block, return empty
		return ""
	}

	// Thinking block complete, return content after it
	f.done = true
	afterThink := text[endIdx+len("</think>"):]
	return strings.TrimPrefix(afterThink, "\n")
}
