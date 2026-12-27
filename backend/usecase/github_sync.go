package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/sync/errgroup"

	"github.com/chaitin/panda-wiki/domain"
	"github.com/chaitin/panda-wiki/log"
	"github.com/chaitin/panda-wiki/pkg/githubsync"
	mq "github.com/chaitin/panda-wiki/repo/mq"
	pgrepo "github.com/chaitin/panda-wiki/repo/pg"
	"github.com/chaitin/panda-wiki/store/cache"
	"github.com/chaitin/panda-wiki/utils"
)

// GitHubSyncUsecase 实现 git 为唯一内容真源的同步模式：
// GitHub 私有仓库的 MD 文章定时/手动同步进知识库，分类按目录结构与
// front-matter 推导，图片自动转存 OSS，变更自动发布触发 RAG 更新。
type GitHubSyncUsecase struct {
	repo        *pgrepo.GitHubSyncRepo
	nodeRepo    *pgrepo.NodeRepository
	navRepo     *pgrepo.NavRepository
	ragRepo     *mq.RAGRepository
	fileUsecase *FileUsecase
	kbUsecase   *KnowledgeBaseUsecase
	cache       *cache.Cache
	logger      *log.Logger
	running     sync.Map // kbID -> struct{}，进程内防重入（单机架构）
}

func NewGitHubSyncUsecase(
	repo *pgrepo.GitHubSyncRepo,
	nodeRepo *pgrepo.NodeRepository,
	navRepo *pgrepo.NavRepository,
	ragRepo *mq.RAGRepository,
	fileUsecase *FileUsecase,
	kbUsecase *KnowledgeBaseUsecase,
	cache *cache.Cache,
	logger *log.Logger,
) *GitHubSyncUsecase {
	return &GitHubSyncUsecase{
		repo:        repo,
		nodeRepo:    nodeRepo,
		navRepo:     navRepo,
		ragRepo:     ragRepo,
		fileUsecase: fileUsecase,
		kbUsecase:   kbUsecase,
		cache:       cache,
		logger:      logger.WithModule("usecase.github_sync"),
	}
}

const (
	githubDefaultBranch    = "main"
	githubDefaultRootNav   = "未分类"
	githubMaxFileSize      = 10 << 20 // 单文件 10MB
	githubSyncWaitInterval = time.Minute
	githubSyncLockTTL      = 10 * time.Minute
	githubSyncRunTimeout   = 5 * time.Minute
	githubSyncMaxConc      = 4
)

// GetConfig 读取配置（token 脱敏）与最近同步状态
func (u *GitHubSyncUsecase) GetConfig(ctx context.Context, kbID string) (*domain.GitHubSyncSetting, error) {
	cfg, err := u.repo.GetSetting(ctx, kbID)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return &domain.GitHubSyncSetting{
			KBID:            kbID,
			Branch:          githubDefaultBranch,
			AutoPublish:     true,
			IntervalMinutes: 0,
		}, nil
	}
	hasToken := cfg.Token != ""
	cfg.Token = ""
	cfg.HasToken = hasToken
	return cfg, nil
}

// SaveConfig 保存配置（校验仓库及分支可达，token 加密落库）
func (u *GitHubSyncUsecase) SaveConfig(ctx context.Context, kbID string, req *domain.GitHubSyncSetting) error {
	req.Repo = strings.TrimSpace(req.Repo)
	if err := githubsync.ValidateRepoName(req.Repo); err != nil {
		return err
	}
	req.Branch = strings.TrimSpace(req.Branch)
	if req.Branch == "" {
		req.Branch = githubDefaultBranch
	}
	if req.IntervalMinutes < 0 || req.IntervalMinutes > 1440 {
		return fmt.Errorf("interval_minutes must be between 0 and 1440")
	}
	req.AutoTranslateLanguages = utils.UniqueLanguages(req.AutoTranslateLanguages)

	// 先读取已有配置用于解密已有 token 并做仓/分支外网连通性校验（严禁在 DB 锁内执行网络请求）
	existing, err := u.repo.GetSetting(ctx, kbID)
	if err != nil {
		return err
	}

	rawToken := strings.TrimSpace(req.Token)
	plainToken := rawToken
	if plainToken == "" && existing != nil {
		plainToken = utils.DecryptSecret(existing.Token)
	}

	repoChanged := existing == nil || existing.Repo != req.Repo || existing.Branch != req.Branch
	if req.Enabled || rawToken != "" || repoChanged {
		client := githubsync.NewClient(plainToken)
		if err := client.VerifyRepoAndBranch(ctx, req.Repo, req.Branch); err != nil {
			return fmt.Errorf("github repo verify failed: %w", err)
		}
	}

	// R2-F13：在 FOR UPDATE 锁行事务内基于最新持久化配置原子合并运行态字段并严格自增 ConfigVersion，
	// 杜绝并发保存共享同一 ConfigVersion 绕过同步写回保护。
	return u.repo.SaveSettingAtomic(ctx, kbID, func(latest *domain.GitHubSyncSetting) (*domain.GitHubSyncSetting, error) {
		next := *req
		next.HasToken = false
		tokenToStore := plainToken
		if rawToken == "" && latest != nil {
			tokenToStore = utils.DecryptSecret(latest.Token)
		}
		next.Token = utils.EncryptSecret(tokenToStore)

		if latest != nil {
			next.LastSyncAt = latest.LastSyncAt
			next.LastSyncResult = latest.LastSyncResult
			next.LastCommitSHA = latest.LastCommitSHA
			next.LastSyncHasPendingWork = latest.LastSyncHasPendingWork
			next.LastSyncHasPendingPublish = latest.LastSyncHasPendingPublish
		}

		latestRepoChanged := latest == nil || latest.Repo != next.Repo || latest.Branch != next.Branch
		behaviorChanged := latestRepoChanged ||
			latest.DeleteOrphans != next.DeleteOrphans ||
			latest.AutoPublish != next.AutoPublish ||
			!slices.Equal(utils.UniqueLanguages(latest.AutoTranslateLanguages), next.AutoTranslateLanguages)
		if behaviorChanged {
			// 仓库/分支/自动发布/自动翻译等策略变化时清除 HEAD 快照，确保下次同步完整对账。
			next.LastCommitSHA = ""
			next.LastSyncHasPendingWork = true
		}
		return &next, nil
	})
}

// TriggerSync 手动触发一次同步（同步执行，完成后返回结果）
func (u *GitHubSyncUsecase) TriggerSync(ctx context.Context, kbID, userID string) (*domain.GitHubSyncResult, error) {
	cfg, err := u.repo.GetSetting(ctx, kbID)
	if err != nil {
		return nil, err
	}
	if cfg == nil || cfg.Repo == "" {
		return nil, fmt.Errorf("github sync is not configured for this kb")
	}
	return u.RunSync(ctx, cfg, fmt.Sprintf("manual:%s", userID))
}

// RunSync 执行一次完整同步
func (u *GitHubSyncUsecase) RunSync(ctx context.Context, cfg *domain.GitHubSyncSetting, trigger string) (*domain.GitHubSyncResult, error) {
	if cfg.Repo == "" {
		return nil, fmt.Errorf("repo is not configured")
	}
	if _, loaded := u.running.LoadOrStore(cfg.KBID, struct{}{}); loaded {
		return nil, fmt.Errorf("sync already running for this kb")
	}
	defer u.running.Delete(cfg.KBID)

	if u.cache != nil {
		lockKey := "github_sync_lock:" + cfg.KBID
		lockToken := uuid.NewString()
		acquired, lockErr := u.cache.AcquireLockWithTTL(ctx, lockKey, lockToken, githubSyncLockTTL)
		if lockErr != nil {
			// 分布式锁异常属不确定态：fail closed 立即中止并报可重试错误，绝不无锁并发写入。
			return nil, fmt.Errorf("acquire github sync distributed lock failed (retryable): %w", lockErr)
		}
		if !acquired {
			return nil, fmt.Errorf("sync already running for this kb")
		}
		defer func() {
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := u.cache.ReleaseLockWithToken(releaseCtx, lockKey, lockToken); err != nil {
				u.logger.Warn("release github sync distributed lock failed", log.String("kb_id", cfg.KBID), log.Error(err))
			}
		}()
	}

	// F14：RunSync 统一强制短于 Redis 锁 TTL（10m）的硬超时（5m），避免手动同步长尾超过锁过期后并发写删。
	syncCtx, syncCancel := context.WithTimeout(ctx, githubSyncRunTimeout)
	defer syncCancel()

	start := time.Now()
	result := &domain.GitHubSyncResult{}

	token := utils.DecryptSecret(cfg.Token)
	client := githubsync.NewClient(token)

	// 0. 锁定目标分支的不可变 HEAD commit SHA：全程按 headSHA 拉树/正文/图片，消除跨 commit 错配（F13）。
	headSHA, headErr := client.GetBranchHeadSHA(syncCtx, cfg.Repo, cfg.Branch)
	if headErr != nil {
		u.recordSyncFailure(syncCtx, cfg, headErr, start)
		return nil, headErr
	}
	if headSHA == "" {
		err := fmt.Errorf("empty branch head sha for %s@%s", cfg.Repo, cfg.Branch)
		u.recordSyncFailure(syncCtx, cfg, err, start)
		return nil, err
	}
	if cfg.LastCommitSHA == headSHA && !cfg.LastSyncHasPendingWork && !cfg.LastSyncHasPendingPublish {
		result.Duration = time.Since(start).Round(time.Millisecond).String()
		shortSHA := headSHA
		if len(shortSHA) > 8 {
			shortSHA = shortSHA[:8]
		}
		summary := fmt.Sprintf("up-to-date @ %s (%s)", shortSHA, result.Duration)
		if err := u.repo.UpdateSyncStatus(syncCtx, cfg.KBID, cfg.ConfigVersion, time.Now(), summary, headSHA, false, false); err != nil {
			u.logger.Error("save up-to-date sync status failed", log.Error(err))
		}
		return result, nil
	}

	// 1. 按不可变 headSHA 拉取仓库文件树（F13）
	tree, err := client.GetTree(syncCtx, cfg.Repo, headSHA)
	if err != nil {
		u.recordSyncFailure(syncCtx, cfg, err, start)
		return nil, err
	}

	// 当前仓库路径集合（文件 + 目录，用于孤儿检测）
	currentPaths := make(map[string]struct{}, len(tree))
	mdPaths := make([]string, 0, len(tree))
	treeByPath := make(map[string]githubsync.TreeEntry, len(tree))
	for _, entry := range tree {
		currentPaths[entry.Path] = struct{}{}
		treeByPath[entry.Path] = entry
		if entry.Type == "blob" && githubsync.IsMarkdown(entry.Path) && !githubsync.ShouldIgnore(entry.Path) {
			mdPaths = append(mdPaths, entry.Path)
		}
	}
	// 稳定处理顺序（文件名字母序）
	sort.Strings(mdPaths)

	// 2. 已同步节点映射（文档以仓库路径为键，目录以 folder:<navID>/<dir> 为键防跨栏目碰撞）
	synced, err := u.repo.GetSyncedNodes(syncCtx, cfg.KBID, cfg.Repo)
	if err != nil {
		return nil, err
	}
	syncedByPath := make(map[string]pgrepo.GitHubSyncedNode, len(synced))
	// 单次同步跨文档图片 SHA 内存复用缓存：预加载所有已同步节点的图片映射，避免重复拉取与上传。
	sharedImageCache := newSyncImageCache()
	for _, n := range synced {
		key := n.Path
		if n.Type == int(domain.NodeTypeFolder) && !strings.HasPrefix(key, "folder:") {
			key = "folder:" + n.NavId + "/" + key
		}
		syncedByPath[key] = n
		if len(n.ImagesJSON) > 0 {
			var imgs map[string]string
			if json.Unmarshal(n.ImagesJSON, &imgs) == nil {
				for k, v := range imgs {
					if k != "" && v != "" {
						sharedImageCache.Set(k, v)
					}
				}
			}
		}
	}

	// 3. 现有 nav 列表（按名称匹配复用）
	existingNavs, err := u.navRepo.GetList(syncCtx, cfg.KBID)
	if err != nil {
		return nil, err
	}
	navByName := make(map[string]string, len(existingNavs))
	for _, n := range existingNavs {
		navByName[n.Name] = n.ID
	}

	// getOrCreateNav 按名称取/建栏目
	getOrCreateNav := func(name string) (string, error) {
		name = strings.TrimSpace(name)
		if name == "" {
			name = githubDefaultRootNav
		}
		if id, ok := navByName[name]; ok {
			return id, nil
		}
		nav := &domain.Nav{ID: uuid.NewString(), KbID: cfg.KBID, Name: name}
		if err := u.navRepo.Create(syncCtx, nav, nil); err != nil {
			return "", fmt.Errorf("create nav %q failed: %w", name, err)
		}
		navByName[name] = nav.ID
		return nav.ID, nil
	}

	changedNodeIDs := make([]string, 0)
	translateTargets := make(map[string]githubSyncTranslateTask) // nodeID -> 缺失语种 / 真实源版本 key / overwrite 标志
	targetLangs := utils.UniqueLanguages(cfg.AutoTranslateLanguages)

	// getOrCreateFolders 按目录链取/建文件夹节点，返回最深一级的 parent 节点 id
	getOrCreateFolders := func(ctx context.Context, dir, navID string) (string, error) {
		parentID := ""
		cur := ""
		segs := strings.Split(strings.Trim(dir, "/"), "/")
		for _, seg := range segs {
			if seg == "" {
				continue
			}
			cur = path.Join(cur, seg)
			folderKey := "folder:" + navID + "/" + cur
			if n, ok := syncedByPath[folderKey]; ok {
				parentID = n.ID
				continue
			}
			nodeID, err := u.nodeRepo.Create(ctx, &domain.CreateNodeReq{
				KBID:     cfg.KBID,
				NavId:    navID,
				ParentID: parentID,
				Type:     domain.NodeTypeFolder,
				Name:     seg,
				GitHubSync: &domain.NodeGitHubSync{
					Repo: cfg.Repo,
					Path: folderKey,
				},
			}, "github_sync")
			if err != nil {
				return "", fmt.Errorf("create folder %q failed: %w", cur, err)
			}
			syncedByPath[folderKey] = pgrepo.GitHubSyncedNode{ID: nodeID, NavId: navID, ParentID: parentID, Path: folderKey, Type: int(domain.NodeTypeFolder)}
			changedNodeIDs = append(changedNodeIDs, nodeID)
			result.Created++
			parentID = nodeID
		}
		return parentID, nil
	}

	// 4. 筛选变更文件（F10/F11：同时校验 md SHA、关联图片 SHA、待发布态与缺失译文语种），并发拉取（errgroup 上限 4）
	type fetchSlot struct {
		mdPath string
		sha    string
		doc    *preparedSyncDoc
		err    error
	}
	toFetch := make([]fetchSlot, 0, len(mdPaths))
	for _, mdPath := range mdPaths {
		entry := treeByPath[mdPath]
		if existing, ok := syncedByPath[mdPath]; ok {
			decision := evaluateSyncedFileSkip(existing, entry.SHA, treeByPath, cfg.AutoPublish, targetLangs)
			if decision.skipFetch {
				result.Skipped++
				if decision.needsPublish && existing.ID != "" {
					changedNodeIDs = append(changedNodeIDs, existing.ID)
				}
				if len(decision.missingTranslateLangs) > 0 && existing.ID != "" {
					if _, exists := translateTargets[existing.ID]; !exists {
						sourceKey := ""
						if curNode, loadErr := u.nodeRepo.GetNodeByID(syncCtx, existing.ID); loadErr == nil && curNode != nil {
							sourceKey = pgrepo.NodeSourceContentKey(curNode.Name, curNode.Content, curNode.Meta.Summary)
						}
						// R2-F10：补译场景仅投递缺失语种且 overwrite=false，保护已有人工译文。
						translateTargets[existing.ID] = buildSyncedTranslateTask(decision.missingTranslateLangs, sourceKey, false)
					}
				}
				continue
			}
		}
		toFetch = append(toFetch, fetchSlot{mdPath: mdPath, sha: entry.SHA})
	}

	if len(toFetch) > 0 {
		g, gCtx := errgroup.WithContext(syncCtx)
		g.SetLimit(githubSyncMaxConc)
		for i := range toFetch {
			idx := i
			g.Go(func() error {
				prepared, prepErr := u.prepareSyncDoc(gCtx, client, cfg, headSHA, toFetch[idx].mdPath, toFetch[idx].sha, treeByPath, sharedImageCache)
				toFetch[idx].doc = prepared
				toFetch[idx].err = prepErr
				return nil // 单文件失败不取消同批其他文件拉取
			})
		}
		_ = g.Wait()
	}

	if err := syncCtx.Err(); err != nil {
		u.recordSyncFailure(ctx, cfg, fmt.Errorf("github sync timed out before db persistence: %w", err), start)
		return nil, err
	}

	// 按确定性顺序落盘 DB，保证栏目/目录创建无并发竞争
	for _, slot := range toFetch {
		if err := syncCtx.Err(); err != nil {
			u.recordSyncFailure(ctx, cfg, fmt.Errorf("github sync aborted due to timeout: %w", err), start)
			return nil, err
		}
		if slot.err != nil {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", slot.mdPath, slot.err))
			u.logger.Error("sync md file failed", log.String("path", slot.mdPath), log.Error(slot.err))
			continue
		}
		nodeID, actualSummary, changed, err := u.persistPreparedSyncDoc(syncCtx, cfg, slot.doc, len(targetLangs) > 0, getOrCreateNav, getOrCreateFolders, syncedByPath, result)
		if err != nil {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", slot.mdPath, err))
			u.logger.Error("persist synced md file failed", log.String("path", slot.mdPath), log.Error(err))
			continue
		}
		if changed && nodeID != "" {
			changedNodeIDs = append(changedNodeIDs, nodeID)
			if len(targetLangs) > 0 {
				// R2-F9 + G3：使用节点真实落库后的 meta.summary 计算 SourceContentKey，避免已有 AI 摘要文档被误判 stale 而漏译。
				sourceKey := pgrepo.NodeSourceContentKey(slot.doc.title, slot.doc.content, actualSummary)
				translateTargets[nodeID] = buildSyncedTranslateTask(targetLangs, sourceKey, true)
			}
		}
	}

	// 5. 孤儿删除（git 为唯一真源，且开关开启时）：删除、PG rag_jobs 清理与待发布标记同事务落盘（R2-F12 + R2-F20）
	if cfg.DeleteOrphans {
		for p, n := range syncedByPath {
			if err := syncCtx.Err(); err != nil {
				u.recordSyncFailure(ctx, cfg, fmt.Errorf("github sync aborted before orphan delete: %w", err), start)
				return nil, err
			}
			if strings.HasPrefix(p, "folder:") || n.Type != int(domain.NodeTypeDocument) {
				continue
			}
			if _, ok := currentPaths[p]; ok {
				continue
			}
			if _, err := u.nodeRepo.DeleteGitHubOrphanAndMarkPendingPublish(syncCtx, cfg.KBID, []string{n.ID}); err != nil {
				result.Failed++
				result.Errors = append(result.Errors, fmt.Sprintf("delete %s: %v", p, err))
				continue
			}
			result.Deleted++
			delete(syncedByPath, p)
		}
	}

	// 6. 自动发布：包含本次变更、本次删除或上次纯删除留下的待发布标记（F10）
	publishFailed := false
	needPublish := cfg.AutoPublish && (len(changedNodeIDs) > 0 || result.Deleted > 0 || cfg.LastSyncHasPendingPublish)
	if needPublish {
		if err := syncCtx.Err(); err != nil {
			publishFailed = true
			result.Errors = append(result.Errors, fmt.Sprintf("auto publish aborted: %v", err))
		} else {
			sort.Strings(changedNodeIDs)
			uniqueChanged := slices.Compact(changedNodeIDs)
			if _, err := u.kbUsecase.CreateKBRelease(syncCtx, &domain.CreateKBReleaseReq{
				KBID:    cfg.KBID,
				Message: fmt.Sprintf("GitHub sync (%s)", trigger),
				Tag:     time.Now().Format("github-20060102-150405"),
				NodeIDs: uniqueChanged,
			}, "github_sync"); err != nil {
				publishFailed = true
				u.logger.Error("auto publish after sync failed", log.Error(err))
				result.Errors = append(result.Errors, fmt.Sprintf("auto publish: %v", err))
			}
		}
	}

	// 7. 自动增量 AI 翻译：将变更文档及缺失目标语种的既有文档入队（携带真实源版本 key 与 overwrite 标志，F10/F11/R2-F9/R2-F10）
	translateEnqueueFailed := false
	if len(targetLangs) > 0 && len(translateTargets) > 0 {
		docIDs := make([]string, 0, len(translateTargets))
		for id := range translateTargets {
			docIDs = append(docIDs, id)
		}
		sort.Strings(docIDs)
		translateReqs := make([]*domain.NodeReleaseVectorRequest, 0, len(docIDs))
		for _, nodeID := range docIDs {
			task := translateTargets[nodeID]
			translateReqs = append(translateReqs, &domain.NodeReleaseVectorRequest{
				KBID:             cfg.KBID,
				NodeID:           nodeID,
				Action:           "translate",
				TargetLanguages:  task.langs,
				AutoPublish:      cfg.AutoPublish,
				Overwrite:        task.overwrite,
				SourceContentKey: task.sourceKey,
			})
		}
		if err := u.ragRepo.AsyncUpdateNodeReleaseVector(syncCtx, translateReqs); err != nil {
			translateEnqueueFailed = true
			u.logger.Error("enqueue auto-translate jobs after github sync failed", log.Error(err))
			result.Errors = append(result.Errors, fmt.Sprintf("auto translate enqueue: %v", err))
		}
	}

	result.Duration = time.Since(start).Round(time.Millisecond).String()
	// R2-F12：若本轮仍有异步翻译在途，暂不推进 HEAD 并保持 pending，待下轮对账确认全部译文与发布完成后再推进 HEAD。
	pendingTranslate := len(targetLangs) > 0 && len(translateTargets) > 0
	hasPendingWork := result.Failed > 0 || publishFailed || translateEnqueueFailed || pendingTranslate
	committedSHA := ""
	if !hasPendingWork {
		committedSHA = headSHA
	}
	u.recordSyncSuccess(ctx, cfg, result, committedSHA, hasPendingWork, publishFailed)
	return result, nil
}

type preparedSyncDoc struct {
	mdPath    string
	sha       string
	navName   string
	folderDir string
	title     string
	content   string
	emoji     string
	order     *float64
	images    map[string]string
}

// syncImageCache 在单次同步中跨文档复用已上传图片（repoImagePath:blobSHA -> /static-file/...），
// 避免多篇文档引用同一图片时重复从 GitHub 下载并上传 OSS。
type syncImageCache struct {
	mu   sync.RWMutex
	urls map[string]string
}

func newSyncImageCache() *syncImageCache {
	return &syncImageCache{urls: make(map[string]string)}
}

func (c *syncImageCache) Get(key string) (string, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	v, ok := c.urls[key]
	return v, ok
}

func (c *syncImageCache) Set(key, val string) {
	c.mu.Lock()
	c.urls[key] = val
	c.mu.Unlock()
}

type githubSyncTranslateTask struct {
	langs     []string
	sourceKey string
	overwrite bool
}

func buildSyncedTranslateTask(langs []string, sourceKey string, overwrite bool) githubSyncTranslateTask {
	return githubSyncTranslateTask{
		langs:     utils.UniqueLanguages(langs),
		sourceKey: sourceKey,
		overwrite: overwrite,
	}
}

type syncedFileSkipDecision struct {
	skipFetch             bool
	needsPublish          bool
	missingTranslateLangs []string
}

// evaluateSyncedFileSkip 判断已同步文件是否可以跳过拉取（F10/F11）：
// 1) md blob SHA 变化 → 不可跳过
// 2) 引用的任意图片 blob SHA 变化或被删除 → 不可跳过（避免仅换图被误跳过）
// 3) 开启 autoPublish 且节点仍未处于 Published（上次发布失败）→ 跳过拉取但纳入本次发布
// 4) 配置了自动翻译目标语种且节点缺少任一目标语种译文 → 跳过拉取但补入翻译队列（F10）
func evaluateSyncedFileSkip(
	existing pgrepo.GitHubSyncedNode,
	entrySHA string,
	treeByPath map[string]githubsync.TreeEntry,
	autoPublish bool,
	targetTranslateLangs []string,
) syncedFileSkipDecision {
	if existing.SHA == "" || existing.SHA != entrySHA {
		return syncedFileSkipDecision{}
	}
	if len(existing.ImagesJSON) > 0 {
		var imgs map[string]string
		if err := json.Unmarshal(existing.ImagesJSON, &imgs); err == nil {
			for cacheKey := range imgs {
				sep := strings.LastIndex(cacheKey, ":")
				if sep <= 0 || sep >= len(cacheKey)-1 {
					continue
				}
				imgPath := cacheKey[:sep]
				imgSHA := cacheKey[sep+1:]
				entry, ok := treeByPath[imgPath]
				if !ok || entry.SHA != imgSHA {
					return syncedFileSkipDecision{}
				}
			}
		}
	}

	decision := syncedFileSkipDecision{skipFetch: true}
	if autoPublish && existing.Status != int(domain.NodeStatusPublished) {
		decision.needsPublish = true
	}
	if len(targetTranslateLangs) > 0 {
		existingLangs := make(map[string]domain.NodeTranslationContent)
		if len(existing.TranslationsJSON) > 0 {
			var raw map[string]domain.NodeTranslationContent
			if err := json.Unmarshal(existing.TranslationsJSON, &raw); err == nil {
				for lang, tr := range raw {
					if code := utils.NormalizeLanguageCode(lang); code != "" {
						existingLangs[code] = tr
					}
				}
			}
		}
		for _, target := range targetTranslateLangs {
			code := utils.NormalizeLanguageCode(target)
			if code == "" {
				continue
			}
			tr, ok := existingLangs[code]
			if !ok || (strings.TrimSpace(tr.Name) == "" && strings.TrimSpace(tr.Content) == "") {
				decision.missingTranslateLangs = append(decision.missingTranslateLangs, code)
			}
		}
	}
	return decision
}

func shouldSkipSyncedFile(
	existing pgrepo.GitHubSyncedNode,
	entrySHA string,
	treeByPath map[string]githubsync.TreeEntry,
	autoPublish bool,
) (skip bool, needsPublishOnly bool) {
	d := evaluateSyncedFileSkip(existing, entrySHA, treeByPath, autoPublish, nil)
	return d.skipFetch, d.needsPublish
}

// prepareSyncDoc 并发安全地按固定 commitRef（headSHA）完成单文件的网络拉取、front-matter 解析与图片转存（F13）。
func (u *GitHubSyncUsecase) prepareSyncDoc(
	ctx context.Context,
	client *githubsync.Client,
	cfg *domain.GitHubSyncSetting,
	commitRef, mdPath, sha string,
	treeByPath map[string]githubsync.TreeEntry,
	imageCache *syncImageCache,
) (*preparedSyncDoc, error) {
	raw, err := client.GetRaw(ctx, cfg.Repo, commitRef, mdPath, githubMaxFileSize)
	if err != nil {
		return nil, err
	}
	doc, err := githubsync.ParseFrontMatter(raw)
	if err != nil {
		return nil, err
	}
	if doc.FrontMatter.Order != nil && (*doc.FrontMatter.Order < 0 || *doc.FrontMatter.Order > domain.MaxPosition) {
		return nil, fmt.Errorf("front-matter order %v out of range [0, %v]", *doc.FrontMatter.Order, domain.MaxPosition)
	}

	dir := path.Dir(mdPath)
	navName := doc.FrontMatter.Category
	if navName == "" && dir != "." {
		navName = strings.SplitN(dir, "/", 2)[0]
	}

	newImages := make(map[string]string)
	content := doc.Body
	for _, ref := range githubsync.ExtractImageRefs(content) {
		repoImagePath := githubsync.ResolveRelativePath(dir, ref.Path)
		if !githubsync.IsImage(repoImagePath) {
			u.logger.Warn("skip non-image reference in markdown", log.String("image", repoImagePath))
			continue
		}
		imgEntry, hasImgEntry := treeByPath[repoImagePath]
		cacheKey := ""
		if hasImgEntry && imgEntry.SHA != "" {
			cacheKey = repoImagePath + ":" + imgEntry.SHA
		}
		if cacheKey != "" {
			if cachedURL, ok := imageCache.Get(cacheKey); ok && cachedURL != "" {
				newImages[cacheKey] = cachedURL
				content = strings.Replace(content, ref.FullText,
					fmt.Sprintf("![%s](%s)", ref.Alt, cachedURL), 1)
				continue
			}
		}

		// F13：图片下载或上传失败必须报错阻塞该文件标记为已同步，禁止把失败图片静默当成功跳过。
		img, err := client.GetRaw(ctx, cfg.Repo, commitRef, repoImagePath, githubMaxFileSize)
		if err != nil {
			return nil, fmt.Errorf("sync image %s failed: %w", repoImagePath, err)
		}
		key, err := u.fileUsecase.UploadFileFromBytes(ctx, cfg.KBID, path.Base(repoImagePath), img)
		if err != nil {
			return nil, fmt.Errorf("upload synced image %s failed: %w", repoImagePath, err)
		}
		staticURL := "/static-file/" + key
		if cacheKey != "" {
			imageCache.Set(cacheKey, staticURL)
			newImages[cacheKey] = staticURL
		}
		content = strings.Replace(content, ref.FullText,
			fmt.Sprintf("![%s](%s)", ref.Alt, staticURL), 1)
	}

	title := doc.FrontMatter.Title
	if title == "" {
		title = githubsync.TitleFromPath(mdPath)
	}

	folderDir := ""
	if dir != "." {
		if doc.FrontMatter.Category != "" {
			folderDir = strings.Trim(dir, "/")
		} else if strings.Contains(strings.Trim(dir, "/"), "/") {
			folderDir = strings.SplitN(strings.Trim(dir, "/"), "/", 2)[1]
		}
	}

	return &preparedSyncDoc{
		mdPath:    mdPath,
		sha:       sha,
		navName:   navName,
		folderDir: folderDir,
		title:     title,
		content:   content,
		emoji:     doc.FrontMatter.Emoji,
		order:     doc.FrontMatter.Order,
		images:    newImages,
	}, nil
}

// persistPreparedSyncDoc 将拉取并解析完成的文档写入数据库（栏目/目录/节点与 github_sync 映射），
// 并返回落库后节点真实的 meta.summary 供计算 SourceContentKey（R2-F9 + G3）。
func (u *GitHubSyncUsecase) persistPreparedSyncDoc(
	ctx context.Context,
	cfg *domain.GitHubSyncSetting,
	prepared *preparedSyncDoc,
	clearStaleTranslations bool,
	getOrCreateNav func(string) (string, error),
	getOrCreateFolders func(context.Context, string, string) (string, error),
	syncedByPath map[string]pgrepo.GitHubSyncedNode,
	result *domain.GitHubSyncResult,
) (string, string, bool, error) {
	navID, err := getOrCreateNav(prepared.navName)
	if err != nil {
		return "", "", false, err
	}
	parentID, err := getOrCreateFolders(ctx, prepared.folderDir, navID)
	if err != nil {
		return "", "", false, err
	}

	contentType := domain.ContentTypeMD
	syncInfo := &domain.NodeGitHubSync{
		Repo:   cfg.Repo,
		Path:   prepared.mdPath,
		SHA:    prepared.sha,
		Images: prepared.images,
	}

	existing, hasExisting := syncedByPath[prepared.mdPath]
	if hasExisting && existing.Type == int(domain.NodeTypeDocument) {
		if err := u.nodeRepo.UpdateNodeContent(ctx, &domain.UpdateNodeReq{
			ID:                existing.ID,
			KBID:              cfg.KBID,
			NavId:             &navID,
			ParentID:          &parentID,
			Name:              &prepared.title,
			Content:           &prepared.content,
			Emoji:             &prepared.emoji,
			ContentType:       &contentType,
			Position:          prepared.order,
			GitHubSync:        syncInfo,
			ClearTranslations: clearStaleTranslations,
		}, "github_sync"); err != nil {
			return "", "", false, fmt.Errorf("update node failed: %w", err)
		}
		actualSummary := existing.Summary
		if latestNode, getErr := u.nodeRepo.GetNodeByID(ctx, existing.ID); getErr == nil && latestNode != nil {
			actualSummary = latestNode.Meta.Summary
		}
		syncedByPath[prepared.mdPath] = pgrepo.GitHubSyncedNode{
			ID:       existing.ID,
			NavId:    navID,
			ParentID: parentID,
			Path:     prepared.mdPath,
			SHA:      prepared.sha,
			Summary:  actualSummary,
			Type:     int(domain.NodeTypeDocument),
		}
		result.Updated++
		return existing.ID, actualSummary, true, nil
	}

	nodeID, err := u.nodeRepo.Create(ctx, &domain.CreateNodeReq{
		KBID:        cfg.KBID,
		NavId:       navID,
		ParentID:    parentID,
		Type:        domain.NodeTypeDocument,
		Name:        prepared.title,
		Content:     prepared.content,
		Emoji:       prepared.emoji,
		ContentType: &contentType,
		Position:    prepared.order,
		GitHubSync:  syncInfo,
	}, "github_sync")
	if err != nil {
		return "", "", false, fmt.Errorf("create node failed: %w", err)
	}
	syncedByPath[prepared.mdPath] = pgrepo.GitHubSyncedNode{
		ID:       nodeID,
		NavId:    navID,
		ParentID: parentID,
		Path:     prepared.mdPath,
		SHA:      prepared.sha,
		Type:     int(domain.NodeTypeDocument),
	}
	result.Created++
	return nodeID, "", true, nil
}

// recordSyncSuccess 回写成功状态（使用独立短超时上下文，不继承可能已耗尽的同步超时，并携带 ConfigVersion 防覆盖并发配置）
func (u *GitHubSyncUsecase) recordSyncSuccess(ctx context.Context, cfg *domain.GitHubSyncSetting, result *domain.GitHubSyncResult, committedSHA string, hasPendingWork, hasPendingPublish bool) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	now := time.Now()
	summary := fmt.Sprintf("created=%d updated=%d skipped=%d deleted=%d failed=%d (%s)",
		result.Created, result.Updated, result.Skipped, result.Deleted, result.Failed, result.Duration)
	if len(result.Errors) > 0 {
		summary += " errors: " + strings.Join(result.Errors, "; ")
	}
	if err := u.repo.UpdateSyncStatus(saveCtx, cfg.KBID, cfg.ConfigVersion, now, summary, committedSHA, hasPendingWork, hasPendingPublish); err != nil {
		u.logger.Error("save sync result failed", log.Error(err))
	}
}

// recordSyncFailure 回写失败状态
func (u *GitHubSyncUsecase) recordSyncFailure(ctx context.Context, cfg *domain.GitHubSyncSetting, syncErr error, start time.Time) {
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	now := time.Now()
	summary := fmt.Sprintf("failed after %s: %v", time.Since(start).Round(time.Millisecond), syncErr)
	if err := u.repo.UpdateSyncStatus(saveCtx, cfg.KBID, cfg.ConfigVersion, now, summary, "", true, cfg.LastSyncHasPendingPublish); err != nil {
		u.logger.Error("save sync failure failed", log.Error(err))
	}
}

// StartSyncLoop 启动定时同步循环（每分钟检查一次到期配置），随主进程优雅退出
func (u *GitHubSyncUsecase) StartSyncLoop(ctx context.Context) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				u.logger.Error("github sync loop panicked", log.Any("panic", r))
			}
		}()
		ticker := time.NewTicker(githubSyncWaitInterval)
		defer ticker.Stop()

		var lastRun sync.Map
		sem := make(chan struct{}, githubSyncMaxConc)

		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cfgs, err := u.repo.ListEnabledSettings(ctx)
				if err != nil {
					u.logger.Error("list github sync settings failed", log.Error(err))
					continue
				}
				for _, cfg := range cfgs {
					if cfg.IntervalMinutes <= 0 {
						continue
					}
					var last time.Time
					if v, ok := lastRun.Load(cfg.KBID); ok {
						last = v.(time.Time)
					}
					if cfg.LastSyncAt != nil && cfg.LastSyncAt.After(last) {
						last = *cfg.LastSyncAt
					}
					if !last.IsZero() && time.Since(last) < time.Duration(cfg.IntervalMinutes)*time.Minute {
						continue
					}
					if _, busy := u.running.Load(cfg.KBID); busy {
						continue
					}
					lastRun.Store(cfg.KBID, time.Now())

					cfgCopy := *cfg
					go func(c domain.GitHubSyncSetting) {
						defer func() {
							if r := recover(); r != nil {
								u.logger.Error("scheduled github sync panicked", log.String("kb_id", c.KBID), log.Any("panic", r))
							}
						}()
						select {
						case sem <- struct{}{}:
							defer func() { <-sem }()
						case <-ctx.Done():
							return
						}
						syncCtx, cancel := context.WithTimeout(ctx, githubSyncRunTimeout)
						defer cancel()
						if _, err := u.RunSync(syncCtx, &c, "scheduled"); err != nil {
							u.logger.Error("scheduled github sync failed", log.String("kb_id", c.KBID), log.Error(err))
						}
					}(cfgCopy)
				}
			}
		}
	}()
}
