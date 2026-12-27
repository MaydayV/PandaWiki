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

	// 读取已有配置：保留历史同步状态与已有 token（前端不回传明文 token）
	existing, err := u.repo.GetSetting(ctx, kbID)
	if err != nil {
		return err
	}
	if existing != nil {
		req.LastSyncAt = existing.LastSyncAt
		req.LastSyncResult = existing.LastSyncResult
		req.LastCommitSHA = existing.LastCommitSHA
		req.LastSyncHasPendingWork = existing.LastSyncHasPendingWork
	}

	rawToken := strings.TrimSpace(req.Token)
	plainToken := rawToken
	if plainToken == "" && existing != nil {
		plainToken = utils.DecryptSecret(existing.Token)
	}

	repoChanged := existing == nil || existing.Repo != req.Repo || existing.Branch != req.Branch
	syncBehaviorChanged := repoChanged ||
		existing.DeleteOrphans != req.DeleteOrphans ||
		existing.AutoPublish != req.AutoPublish ||
		!slices.Equal(utils.UniqueLanguages(existing.AutoTranslateLanguages), req.AutoTranslateLanguages)
	if syncBehaviorChanged {
		// 仓库/分支/自动发布/自动翻译等策略变化时清除 HEAD 快照，确保下次同步完整对账。
		req.LastCommitSHA = ""
		req.LastSyncHasPendingWork = true
	}
	if req.Enabled || rawToken != "" || repoChanged {
		client := githubsync.NewClient(plainToken)
		if err := client.VerifyRepoAndBranch(ctx, req.Repo, req.Branch); err != nil {
			return fmt.Errorf("github repo verify failed: %w", err)
		}
	}

	req.HasToken = false
	// token 加密落库（未配置 ENCRYPTION_KEY 时透传明文，兼容既有行为）
	req.Token = utils.EncryptSecret(plainToken)

	return u.repo.SaveSetting(ctx, kbID, req)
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

	start := time.Now()
	result := &domain.GitHubSyncResult{}

	token := utils.DecryptSecret(cfg.Token)
	client := githubsync.NewClient(token)

	// 0. 快速检查分支 HEAD commit SHA：与上次成功同步一致且无待处理/失败标记时 0 成本跳过
	headSHA, headErr := client.GetBranchHeadSHA(ctx, cfg.Repo, cfg.Branch)
	if headErr != nil {
		u.logger.Warn("fetch branch head sha failed, falling back to full tree sync",
			log.String("kb_id", cfg.KBID),
			log.Error(headErr))
	} else if headSHA != "" && cfg.LastCommitSHA == headSHA && !cfg.LastSyncHasPendingWork {
		result.Duration = time.Since(start).Round(time.Millisecond).String()
		shortSHA := headSHA
		if len(shortSHA) > 8 {
			shortSHA = shortSHA[:8]
		}
		summary := fmt.Sprintf("up-to-date @ %s (%s)", shortSHA, result.Duration)
		if err := u.repo.UpdateSyncStatus(ctx, cfg.KBID, time.Now(), summary, headSHA, false); err != nil {
			u.logger.Error("save up-to-date sync status failed", log.Error(err))
		}
		return result, nil
	}

	// 1. 拉取仓库文件树
	tree, err := client.GetTree(ctx, cfg.Repo, cfg.Branch)
	if err != nil {
		u.recordSyncFailure(ctx, cfg, err, start)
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
	synced, err := u.repo.GetSyncedNodes(ctx, cfg.KBID, cfg.Repo)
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
	existingNavs, err := u.navRepo.GetList(ctx, cfg.KBID)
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
		if err := u.navRepo.Create(ctx, nav, nil); err != nil {
			return "", fmt.Errorf("create nav %q failed: %w", name, err)
		}
		navByName[name] = nav.ID
		return nav.ID, nil
	}

	changedNodeIDs := make([]string, 0)
	changedDocNodeIDs := make([]string, 0)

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

	// 4. 筛选变更文件（F11：同时校验 md SHA、关联图片 SHA 与待发布态），并发拉取文件与转存图片（errgroup 上限 4）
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
			skip, needsPublishOnly := shouldSkipSyncedFile(existing, entry.SHA, treeByPath, cfg.AutoPublish)
			if skip {
				result.Skipped++
				if needsPublishOnly && existing.ID != "" {
					changedNodeIDs = append(changedNodeIDs, existing.ID)
					changedDocNodeIDs = append(changedDocNodeIDs, existing.ID)
				}
				continue
			}
		}
		toFetch = append(toFetch, fetchSlot{mdPath: mdPath, sha: entry.SHA})
	}

	if len(toFetch) > 0 {
		g, gCtx := errgroup.WithContext(ctx)
		g.SetLimit(githubSyncMaxConc)
		for i := range toFetch {
			idx := i
			g.Go(func() error {
				prepared, prepErr := u.prepareSyncDoc(gCtx, client, cfg, toFetch[idx].mdPath, toFetch[idx].sha, treeByPath, sharedImageCache)
				toFetch[idx].doc = prepared
				toFetch[idx].err = prepErr
				return nil // 单文件失败不取消同批其他文件拉取
			})
		}
		_ = g.Wait()
	}

	// 按确定性顺序落盘 DB，保证栏目/目录创建无并发竞争
	for _, slot := range toFetch {
		if slot.err != nil {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", slot.mdPath, slot.err))
			u.logger.Error("sync md file failed", log.String("path", slot.mdPath), log.Error(slot.err))
			continue
		}
		nodeID, changed, err := u.persistPreparedSyncDoc(ctx, cfg, slot.doc, getOrCreateNav, getOrCreateFolders, syncedByPath, result)
		if err != nil {
			result.Failed++
			result.Errors = append(result.Errors, fmt.Sprintf("%s: %v", slot.mdPath, err))
			u.logger.Error("persist synced md file failed", log.String("path", slot.mdPath), log.Error(err))
			continue
		}
		if changed && nodeID != "" {
			changedNodeIDs = append(changedNodeIDs, nodeID)
			changedDocNodeIDs = append(changedDocNodeIDs, nodeID)
		}
	}

	// 5. 孤儿删除（git 为唯一真源，且开关开启时）：删除与 PG rag_jobs 清理同事务落盘
	if cfg.DeleteOrphans {
		for p, n := range syncedByPath {
			if strings.HasPrefix(p, "folder:") || n.Type != int(domain.NodeTypeDocument) {
				continue
			}
			if _, ok := currentPaths[p]; ok {
				continue
			}
			if _, err := u.nodeRepo.DeleteAndEnqueueRagDelete(ctx, cfg.KBID, []string{n.ID}); err != nil {
				result.Failed++
				result.Errors = append(result.Errors, fmt.Sprintf("delete %s: %v", p, err))
				continue
			}
			result.Deleted++
			delete(syncedByPath, p)
		}
	}

	// 6. 自动发布：将本次新建/更新的变更节点走一次 KB release（或孤儿删除时刷新快照），触发 RAG 向量更新
	publishFailed := false
	if cfg.AutoPublish && (len(changedNodeIDs) > 0 || result.Deleted > 0) {
		sort.Strings(changedNodeIDs)
		if _, err := u.kbUsecase.CreateKBRelease(ctx, &domain.CreateKBReleaseReq{
			KBID:    cfg.KBID,
			Message: fmt.Sprintf("GitHub sync (%s)", trigger),
			Tag:     time.Now().Format("github-20060102-150405"),
			NodeIDs: changedNodeIDs,
		}, "github_sync"); err != nil {
			publishFailed = true
			u.logger.Error("auto publish after sync failed", log.Error(err))
			result.Errors = append(result.Errors, fmt.Sprintf("auto publish: %v", err))
		}
	}

	// 7. 自动增量 AI 翻译：将变更文档按 rag_jobs 异步入队（原文 content hash 幂等，翻完按需自动发布并建双语索引）
	translateEnqueueFailed := false
	targetLangs := utils.UniqueLanguages(cfg.AutoTranslateLanguages)
	if len(targetLangs) > 0 && len(changedDocNodeIDs) > 0 {
		sort.Strings(changedDocNodeIDs)
		uniqueDocIDs := slices.Compact(changedDocNodeIDs)
		translateReqs := make([]*domain.NodeReleaseVectorRequest, 0, len(uniqueDocIDs))
		for _, nodeID := range uniqueDocIDs {
			translateReqs = append(translateReqs, &domain.NodeReleaseVectorRequest{
				KBID:            cfg.KBID,
				NodeID:          nodeID,
				Action:          "translate",
				TargetLanguages: targetLangs,
				AutoPublish:     cfg.AutoPublish,
			})
		}
		if err := u.ragRepo.AsyncUpdateNodeReleaseVector(ctx, translateReqs); err != nil {
			translateEnqueueFailed = true
			u.logger.Error("enqueue auto-translate jobs after github sync failed", log.Error(err))
			result.Errors = append(result.Errors, fmt.Sprintf("auto translate enqueue: %v", err))
		}
	}

	result.Duration = time.Since(start).Round(time.Millisecond).String()
	hasPendingWork := result.Failed > 0 || publishFailed || translateEnqueueFailed
	committedSHA := ""
	if !hasPendingWork {
		committedSHA = headSHA
	}
	u.recordSyncSuccess(ctx, cfg, result, committedSHA, hasPendingWork)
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

// shouldSkipSyncedFile 判断已同步文件是否可以跳过拉取（F11）：
// 1) md blob SHA 变化 → 不可跳过
// 2) 引用的任意图片 blob SHA 变化或被删除 → 不可跳过（避免仅换图被误跳过）
// 3) 开启 autoPublish 且节点仍未处于 Published（上次发布失败）→ 跳过拉取但纳入本次发布
func shouldSkipSyncedFile(
	existing pgrepo.GitHubSyncedNode,
	entrySHA string,
	treeByPath map[string]githubsync.TreeEntry,
	autoPublish bool,
) (skip bool, needsPublishOnly bool) {
	if existing.SHA == "" || existing.SHA != entrySHA {
		return false, false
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
					return false, false
				}
			}
		}
	}
	if autoPublish && existing.Status != int(domain.NodeStatusPublished) {
		return true, true
	}
	return true, false
}

// prepareSyncDoc 并发安全地完成单文件的网络拉取、front-matter 解析与图片转存。
func (u *GitHubSyncUsecase) prepareSyncDoc(
	ctx context.Context,
	client *githubsync.Client,
	cfg *domain.GitHubSyncSetting,
	mdPath, sha string,
	treeByPath map[string]githubsync.TreeEntry,
	imageCache *syncImageCache,
) (*preparedSyncDoc, error) {
	raw, err := client.GetRaw(ctx, cfg.Repo, cfg.Branch, mdPath, githubMaxFileSize)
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

		img, err := client.GetRaw(ctx, cfg.Repo, cfg.Branch, repoImagePath, githubMaxFileSize)
		if err != nil {
			u.logger.Warn("sync image failed, keep original link", log.String("image", repoImagePath), log.Error(err))
			continue
		}
		key, err := u.fileUsecase.UploadFileFromBytes(ctx, cfg.KBID, path.Base(repoImagePath), img)
		if err != nil {
			u.logger.Warn("upload synced image failed", log.String("image", repoImagePath), log.Error(err))
			continue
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

// persistPreparedSyncDoc 将拉取并解析完成的文档写入数据库（栏目/目录/节点与 github_sync 映射）。
func (u *GitHubSyncUsecase) persistPreparedSyncDoc(
	ctx context.Context,
	cfg *domain.GitHubSyncSetting,
	prepared *preparedSyncDoc,
	getOrCreateNav func(string) (string, error),
	getOrCreateFolders func(context.Context, string, string) (string, error),
	syncedByPath map[string]pgrepo.GitHubSyncedNode,
	result *domain.GitHubSyncResult,
) (string, bool, error) {
	navID, err := getOrCreateNav(prepared.navName)
	if err != nil {
		return "", false, err
	}
	parentID, err := getOrCreateFolders(ctx, prepared.folderDir, navID)
	if err != nil {
		return "", false, err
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
			ID:          existing.ID,
			KBID:        cfg.KBID,
			NavId:       &navID,
			ParentID:    &parentID,
			Name:        &prepared.title,
			Content:     &prepared.content,
			Emoji:       &prepared.emoji,
			ContentType: &contentType,
			Position:    prepared.order,
			GitHubSync:  syncInfo,
		}, "github_sync"); err != nil {
			return "", false, fmt.Errorf("update node failed: %w", err)
		}
		syncedByPath[prepared.mdPath] = pgrepo.GitHubSyncedNode{
			ID:       existing.ID,
			NavId:    navID,
			ParentID: parentID,
			Path:     prepared.mdPath,
			SHA:      prepared.sha,
			Type:     int(domain.NodeTypeDocument),
		}
		result.Updated++
		return existing.ID, true, nil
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
		return "", false, fmt.Errorf("create node failed: %w", err)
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
	return nodeID, true, nil
}

// recordSyncSuccess 回写成功状态
func (u *GitHubSyncUsecase) recordSyncSuccess(ctx context.Context, cfg *domain.GitHubSyncSetting, result *domain.GitHubSyncResult, committedSHA string, hasPendingWork bool) {
	now := time.Now()
	summary := fmt.Sprintf("created=%d updated=%d skipped=%d deleted=%d failed=%d (%s)",
		result.Created, result.Updated, result.Skipped, result.Deleted, result.Failed, result.Duration)
	if len(result.Errors) > 0 {
		summary += " errors: " + strings.Join(result.Errors, "; ")
	}
	if err := u.repo.UpdateSyncStatus(ctx, cfg.KBID, now, summary, committedSHA, hasPendingWork); err != nil {
		u.logger.Error("save sync result failed", log.Error(err))
	}
}

// recordSyncFailure 回写失败状态
func (u *GitHubSyncUsecase) recordSyncFailure(ctx context.Context, cfg *domain.GitHubSyncSetting, syncErr error, start time.Time) {
	now := time.Now()
	summary := fmt.Sprintf("failed after %s: %v", time.Since(start).Round(time.Millisecond), syncErr)
	if err := u.repo.UpdateSyncStatus(ctx, cfg.KBID, now, summary, "", true); err != nil {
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
