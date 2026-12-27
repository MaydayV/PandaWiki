# 本次修改记录（多语言/版权/提示词）

## 目标与范围
- 多语言：仅前端界面文案的语言切换，不是文档内容翻译。
- 版权信息：开源版也允许自定义版权文案/显示隐藏。
- AI 提示词：支持在管理端编辑并通过新接口读写。
- 文档数量：移除上限校验；后台不展示“文档数量”能力项。

## 多语言策略（重点）
- 语言来源：基于站点设置 `app.settings.language`（管理端“网站语言”）。
- 可选值：`en-US`、`zh-CN`、`auto`。
- `auto`：根据浏览器/请求头 `Accept-Language` 解析语言（前端 SSR 用请求头，客户端用 `navigator.language`）。
- 默认语言：`en-US`（前台 UI 默认英文）。
- 文档内容不参与语言切换，不会自动翻译；多语言只影响界面文案、提示、默认版权等。

## 后端改动摘要
- `AppSettings` 增加 `language` 字段并下发至 Web/Widget info。
- 开源版默认放开自定义版权限制（`AllowCustomCopyright: true`）。
- 新增 Prompt 读写接口：`/api/pro/v1/prompt` (GET/POST)。
  - 读：无记录时返回默认提示词。
  - 写：落地 `settings` 表 `system_prompt` 项，JSON 结构 `{content, summary_content}`。
- 文档数量上限校验已移除（创建节点不再检查 MaxNode）。

## 前端改动摘要
- 管理端新增“网站语言”卡片（Web 设置页）。
- 版权与提示词卡片取消版本限制（开源版可用）。
- Web/App 增加轻量 i18n：
  - `resolveLanguage` 统一解析语言；`dayjs` 语言跟随解析结果。
  - 关键 UI 文案使用 `useI18n()`。
  - 默认版权、提示、状态文案支持中英文。
- 后台隐藏“每个 Wiki 的文档数量”显示（移除 label）。

## 关键文件列表
- 后端：
  - `backend/domain/app.go`（language 字段）
  - `backend/domain/setting.go`（默认语言常量）
  - `backend/domain/license.go`（默认许可放开版权限制）
  - `backend/domain/prompt.go`（Prompt DTO）
  - `backend/repo/pg/prompt.go`（Prompt settings 读写）
  - `backend/usecase/llm.go`（Prompt settings 读写接口）
  - `backend/handler/v1/knowledge_base.go`（prompt API）
  - `backend/usecase/app.go`（language & 默认免责声明）
  - `backend/repo/pg/node.go`（移除文档数上限校验）
- 前端（Web App）：
  - `web/app/src/i18n/*`（locale/messages/useI18n）
  - `web/app/src/provider/index.tsx`（dayjs locale 切换）
  - `web/app/src/app/layout.tsx`（html lang）
  - `web/app/src/components/header/index.tsx`（登出文案）
  - `web/app/src/components/QaModal/*`（问答状态/版权文案）
  - `web/app/src/views/widget/*`（Widget 文案/版权）
  - `web/app/src/views/node/DocContent.tsx`（移除硬编码 dayjs locale）
  - `web/app/src/assets/type/index.ts`（language 字段）
- 前端（Admin）：
  - `web/admin/src/pages/setting/component/CardLanguage.tsx`
  - `web/admin/src/pages/setting/component/CardWeb.tsx`
  - `web/admin/src/pages/setting/component/CardAI.tsx`
  - `web/admin/src/pages/setting/component/CardQaCopyright.tsx`
  - `web/admin/src/pages/setting/component/CardRobot/WebComponent/index.tsx`
  - `web/admin/src/constant/version.ts`（隐藏文档数量 label）

## 注意事项与后续扩展
- 目前 i18n 是轻量字典方式，适合少量文案；如果未来需要大规模翻译，可考虑统一接入 i18next。
- `language` 字段仍由 Web App 的设置读取；Widget 通过 Web App settings 携带语言。
- 若新增文案，记得补齐 `web/app/src/i18n/messages.ts`。
- 若新增 SSR 页面需要语言，统一用 `resolveLanguage` 解析。

## 追加记录（前台文案补齐 i18n）
- 搜索结果页（QA/Widget）补齐结果统计、空状态、摘要缺失、校验失败提示的 i18n。
- 文档贡献编辑页补齐保存/提交/占位/校验提示等文案 i18n。
- 反馈弹窗、Mermaid/Markdown 渲染错误、图片加载占位文案接入 i18n。
- 上传错误提示改为根据当前语言返回（`upload.*` 文案）。
- Widget “敬请期待”提示改为 i18n。

## 部署记录（2026-02-14，Debian VM）
- 目标机器：`deploy@10.211.55.5`
- 线上源码目录：`/home/deploy/pandawiki-src`
- 线上编排目录：`/home/deploy/pandawiki-src/deploy`

### 本次采用方式
- 使用 Git 同步源码到虚拟机（非本机构建部署）。
- 本机创建快照提交后，推送到虚拟机 bare 仓库：
  - `ssh://deploy@10.211.55.5/home/deploy/pandawiki-sync.git`
- 虚拟机工作目录通过 `git fetch + reset` 更新到该提交。

### 关键命令（可复用）
```bash
# 本机：推送当前提交到虚拟机 bare 仓库
git push ssh://deploy@10.211.55.5/home/deploy/pandawiki-sync.git HEAD:refs/heads/deploy-sync

# 虚拟机：更新工作目录到 deploy-sync
git -C /home/deploy/pandawiki-src init
git -C /home/deploy/pandawiki-src remote add sync /home/deploy/pandawiki-sync.git
git -C /home/deploy/pandawiki-src fetch sync deploy-sync
git -C /home/deploy/pandawiki-src reset --hard sync/deploy-sync

# 虚拟机：先构建 admin 前端产物（关键，admin 镜像只 COPY web/admin/dist）
cd /home/deploy/pandawiki-src/web/admin
pnpm install --frozen-lockfile
NODE_OPTIONS=--max-old-space-size=4096 pnpm build

# 虚拟机：重建并拉起核心服务
cd /home/deploy/pandawiki-src/deploy
sudo docker compose build panda-wiki-api panda-wiki-consumer panda-wiki-app panda-wiki-admin
sudo docker compose up -d --force-recreate panda-wiki-api panda-wiki-consumer panda-wiki-app panda-wiki-admin
```

### 本次验收结果
- `docker compose ps` 显示核心服务 `panda-wiki-api / consumer / app / admin` 均为 `Up`。
- `https://127.0.0.1:2443` 返回 `HTTP/2 200`（管理端 HTTPS 正常）。
- `http://127.0.0.1:3010` 返回 `HTTP/1.1 200`（前台正常）。
- `http://127.0.0.1:8000/share/v1/app/web/info` 返回 `HTTP/1.1 200`（API 可用）。

## 追加记录（2026-02-15，前台多语言与样式修复）
- 修复欢迎页配色保存后不生效问题：`/share/v1/app/web/info` 与 `/share/v1/app/widget/info` 在服务端读取改为 `no-store`，避免 SSR 缓存旧配置导致主题不刷新。
- 修复文档页英文元信息显示：
  - 统一改为 `Created {{time}} / Updated {{time}}`。
  - 移除创建者/编辑者账号展示。
  - 修复复制尾巴文案硬编码中文，改为走 i18n。
- 修复英文环境残留中文：
  - 顶部“智能问答”按钮文案改为可传入（header/welcomeHeader/banner）。
  - 前台接入 `qa.chatTab` 作为按钮文案。
  - 底部品牌文案改为可传入，并由前台语言配置输出（默认 `Powered by PandaWiki`）。
  - 兼容历史默认中文版权文案（`本网站由 PandaWiki 提供技术支持`），英文环境自动替换为英文默认值。
  - 目录卡片“查看更多”改为可国际化文案。
- 修复左侧目录英文换行问题：目录标题区域改为单行省略显示，避免 `Catalog` 被错误折行。
- 新增设置项：`设置 -> 前台网站样式个性化` 增加“前台 Logo”上传（PNG），直接写入 `settings.icon`，前台头部和问答弹窗 logo 统一生效。

## 追加记录（2026-02-15，Logo 上传与显示修复）
- 修复 Logo 上传缺少比例校验的问题：
  - `UploadFile` 组件新增可选参数 `requireSquare/squareTolerance/squareErrorMessage`。
  - 前台 Logo 上传启用 1:1 校验，非正方形 PNG 直接提示并阻止上传。
- 修复 Logo 上传后前台不显示的问题：
  - `web/app/.env` 增加 `STATIC_FILE_TARGET=http://panda-wiki-minio:9000`，确保 `next build` 时生成 `/static-file` 正确转发。
  - `web/app/next.config.ts` 的 `/static-file` 转发改为优先使用 `STATIC_FILE_TARGET`，缺失时回退 `TARGET`。
- 前台 Logo 展示稳定性优化：
  - 前台头部与欢迎页头部 Logo 改为固定 `36x36`，并使用 `object-fit: contain`，避免透明 PNG 被裁切或撑变形。
- 虚拟机构建注意：
  - `web/admin` 在 Debian 小内存环境下构建可能 OOM，需使用：
    - `NODE_OPTIONS=--max-old-space-size=4096 pnpm --filter panda-wiki-admin build`

## 追加记录（2026-02-16，安全设置页网络异常修复）
- 根因：安全设置页“内容合规”初始化请求 `GET /api/pro/v1/block`，后端缺少对应路由，页面打开触发 404 并提示“网络异常”。
- 修复：
  - 新增后端接口：
    - `GET /api/pro/v1/block?kb_id=...` 读取屏蔽词
    - `POST /api/pro/v1/block` 保存屏蔽词
  - 屏蔽词保存逻辑落到 `settings` 表 `key=block_words`，并在写入时去重、去空白。
- 验证（VM）：
  - 修复前：`/api/pro/v1/block` 返回 `404`
  - 修复后：登录后 `GET` 返回 `200`，`POST` 保存后再次 `GET` 可读回数据。

## 追加记录（2026-02-16，文档元信息显示开关）
- 新增设置项：`设置 -> 前台网站样式个性化 -> 文档元信息显示`
  - 显示创建时间
  - 显示更新时间
  - 显示字数
- 三个开关默认全开：历史数据未配置时，前台默认按开启处理。
- 前台文档详情页元信息渲染改为按开关动态拼装，支持任意组合显示，分隔符 `·` 自动处理，不会出现多余分隔符。
- 配置持久化字段：
  - `settings.node_meta_settings.show_created_at`
  - `settings.node_meta_settings.show_updated_at`
  - `settings.node_meta_settings.show_word_count`

## 追加记录（2026-02-16，管理员入口与发布页版本查看增强）
- 管理员设置页：
  - “新建用户”按钮移动到“选择已有用户”区域右上角，入口更直观。
- 文档属性弹窗“网络异常”修复：
  - 移除不存在的接口 `GET /api/pro/v1/auth/group/list` 调用，避免 404 触发全局错误提示。
  - 分组选择改为优先读取当前文档已有分组并作为候选项回填，保证属性弹窗可稳定打开与保存。
- 发布页面增强：
  - 新增后端接口 `GET /api/v1/knowledge_base/release/docs`，返回指定版本文档快照及与上一版本对比结果（新增/删除/修改/未变更）。
  - 发布页新增“查看版本”“文档对比”操作，支持在弹窗中查看版本内文档清单、版本差异统计与逐项对比。
  - 本次按复杂度评估暂不新增“回退发布版本”功能，避免引入跨版本状态回写风险。
- 迁移兼容：
  - 在仅保留 `full_fresh_deploy.sql` 的场景下，自动迁移启动逻辑改为“若不存在 `migration/*.up.sql` 则跳过增量迁移”，避免 API 因缺失历史迁移文件启动失败。

## 追加记录（2026-02-16，复制尾巴可配置与连续提问间隔落地）
- 安全设置 -> 内容复制：
  - “增加内容尾巴”新增可编辑文本框，支持自定义复制尾巴内容并持久化到 `settings.copy_append_content`。
  - 默认模板为：
    - `-----------------------------------------`
    - `{{content_from}} {{url}}`
  - 支持变量替换：`{{url}} / {url}`、`{{content_from}} / {content_from}`。
- 前台复制行为：
  - 文档页“复制 Markdown”与全局复制后缀统一改为读取 `copy_append_content`，不再硬编码固定尾巴文案。
  - 当模板为空时自动回退到默认模板，保证兼容历史配置。
- 问答设置：
  - “连续提问时间间隔（敬请期待）”改为可用配置，支持 `0-300` 秒（`0` 表示不限制）。
  - 配置落地字段：`settings.conversation_setting.ask_interval_seconds`。
- 分享问答限流：
  - `/share/v1/chat/message` 与 `/share/v1/chat/widget` 增加连续提问间隔校验。
  - 校验维度：同一知识库 + 应用 + 来源 IP，按最近一次用户消息时间计算剩余等待秒数。
  - 命中时返回：`提问过于频繁，请 N 秒后再试`。
- SQL 现状：
  - 当前仓库仅保留 1 个完整部署 SQL：
    - `backend/store/pg/migration/full_fresh_deploy.sql`
  - 未保留任何增量迁移 SQL 文件。

## 追加记录（2026-02-16，发布版本回滚与 widget 真实交互补齐）
- 版本升级：
  - 乘风版版本号升级为：`FV2.6.1.2111`。
  - 第 6 功能阶段起点提交：`9f001318`。
- 发布版本回滚：
  - 新增后端接口：`POST /api/v1/knowledge_base/release/rollback`。
  - 支持按目标发布版本快照，将相关文档回滚到对应 `node_release_id`。
  - 管理端发布页新增“回滚”操作，当前版本禁用，历史版本可回滚。
- Widget 交互补齐：
  - AI Q&A：恢复“上传图片”真实入口。
  - AI Q&A / Search Docs：接入真实文档候选与输入联想建议，不再依赖半成品占位交互。
- 全新部署可用性修复：
  - 修复全新数据库下前台与 widget 首屏因配置缺失导致的 `500`。
  - 无配置场景下，根路径 `/` 回退到 `/home`，避免首访 `404`。

## 追加记录（2026-02-25，自动配置 API 地址与统计地图稳定性）
- 版本升级：
  - 乘风版版本号升级为：`FV2.6.14.2111`。
- 自动配置模型增强：
  - 初始化流程“自动配置”新增“自定义 API 地址”输入框，默认值为百智云地址 `https://model-square.app.baizhi.cloud/v1`。
  - 后端 `model_mode` 配置新增 `auto_mode_api_base_url` 字段，自动模式校验与 RAG 模型同步时使用该地址。
  - 全新部署 SQL 默认写入 `auto_mode_api_base_url`，避免新站点首次配置缺省值不一致。
- 统计页面地图稳定性：
  - 国家无有效数据时，tooltip 与图层数值统一归零显示，修复显示 `NaN` 的问题。

## 追加记录（2026-03-07，上游 1-5 选择性合并与功能增强）
- 版本升级：
  - 乘风版版本号升级为：`FV2.6.16.2111`。
- 上游能力合并（按乘风版方向选择性吸收）：
  - 新增后端文件 URL 上传接口（管理端与分享端），并补齐 SSRF 防护、重定向拦截与远端文件大小限制。
  - 编辑器支持“粘贴图片链接自动上传转存”（管理端与前台）。
  - 首页 Header 搜索框交互优化（随滚动动态显示）。
  - 修复前端 workspace `dev` 脚本过滤器配置。
- 模型配置增强：
  - 管理端模型参数透传新增 `temperature` 字段。
- 说明：
  - 乘风版坚持“借风而起，向远而行”，在功能迭代中优先保证线上稳定与可维护性。

## 追加记录（2026-12-27，发布 FV2.6.23.2111）
- 版本号：`FV2.6.23.2111`。
- 调整范围：
  - 安全与权限边界深度加固：移植上游 PR #1856、修复 JWT/KB/节点组 ACL 与存量空组检索漏洞、`tags` 显式 NULL、模型维度校验/失败恢复与 RAG 原子分片写入，并完成两轮异构红队（Codex + Grok 4.7）全部 45 项确证缺陷修复。
  - 检索与多语言闭环：`RAG_PROVIDER=pg` 升级为 `pgvector` + `pg_trgm` RRF 混合检索；提升 RAG Job Worker 与 GitHub 同步并发吞吐；新增 Git Push 自动增量 AI 翻译与双语 RAG 隔离检索闭环。
  - 运维与工程治理：新增 `/ready`（PG + Redis）真实探活端点、清理冗余 `blackfriday` 死依赖、统一 `goldmark` 与精简维护文档，同步更新全套默认发布版本号至 `FV2.6.23.2111`。

## 追加记录（2026-12-01，发布 FV2.6.22.2111）
- 版本号：`FV2.6.22.2111`。
- 调整范围：
  - 将 `web/app/package.json` 的 `eslint-config-next` 与 `@next/eslint-plugin-next` 同步升级至 `16.4.6` 并更新 `web/pnpm-lock.yaml`，与上游 PR #1853 完全对齐。
  - 规范修复 `web/app` 中 6 个存量文件（`AiQaContent.tsx`、`provider/index.tsx`、`ConfirmModal.tsx`、`views/editor/index.tsx`、`views/node/DocContent.tsx`、`components/header/index.tsx`）在 `eslint-plugin-react-hooks@7.1.1` 与 `@next/next` 下的全部 11 条 error 与 2 条 warning，`pnpm exec eslint . --max-warnings=0` 零报错零告警通过。
  - 同步更新 `README.md`、`docs/DEPLOYMENT.md`、`docs/CHANGELOG_FV.md`、`docs/deploy/install.sh`、`docs/deploy/docker-compose.build.yml`、`docs/deploy/native/deploy.sh`、`backend/Dockerfile.api` 与后台版本构建配置中的默认发布版本号。

## 追加记录（2026-12-01，发布 FV2.6.21.2111）
- 版本号：`FV2.6.21.2111`。
- 调整范围：
  - 合入上游 `chaitin/PandaWiki` PR #1850 安全加固：共享图片上传补充 `MaxBytesReader` 上限、文件头 MIME 魔数校验与 `UploadImageFile` 扩展名双重拦截（并补充 `file_upload_test.go`）；`MarkDown2` 收敛 HTML 标签白名单与 `<img>`/`<a>` 匹配规则并移除 `ThinkingComponent` 的 `dangerouslySetInnerHTML`（补充 `markdown-security.test.cjs`）；同步加固 Nginx 与 Go 后端 `/static-file/*` 安全响应头（补充 `static_file_test.go`）。
  - 对齐上游 PR #1853（`v3.87.8`）：将 `web/app/package.json` 中的 `next` 声明从 `16.4.1` 对齐为 `16.4.6`。
  - 同步更新 `README.md`、`docs/DEPLOYMENT.md`、`docs/CHANGELOG_FV.md`、`docs/deploy/install.sh`、`docs/deploy/docker-compose.build.yml`、`docs/deploy/native/deploy.sh`、`backend/Dockerfile.api` 与后台版本构建配置中的默认发布版本号。

## 追加记录（2026-11-23，发布 FV2.6.20.2111）
- 版本号：`FV2.6.20.2111`。
- 调整范围：
  - 完善前台（`web/app` 与 `@panda-wiki/ui`）中英双语适配：消除 `auto` 首屏水合差异、新增 `pw_locale` Cookie 与访客端语言切换入口、清理硬编码文案并支持遗留中文反馈标签与免责声明英文映射。
  - 完善分享端与对话接口多语言响应：允许 `X-Lang` / `Accept-Language` 跨域请求头，按请求语言返回分享站点信息、限流提示、SSE 错误与文档详情，并为自动翻译请求增加 `source_language` 参数。
  - 保持后台管理界面全中文，在后台文档编辑器顶部新增「AI 翻译」入口及「多语言 AI 翻译」弹窗。
  - 同步更新 `README.md`、`docs/DEPLOYMENT.md`、`docs/CHANGELOG_FV.md`、`docs/deploy/install.sh`、`docs/deploy/docker-compose.build.yml`、`docs/deploy/native/deploy.sh`、`backend/Dockerfile.api` 与后台版本构建配置中的默认发布版本号。

## 追加记录（2026-11-23，发布 FV2.6.19.2111）
- 版本号：`FV2.6.19.2111`。
- 核心新功能：落地 GitHub 私有仓库 Markdown 文章同步（`pkg/githubsync` + `usecase/github_sync` + `CardGitHubSync`），支持 front-matter 分类/排序、`folder:<navID>/<dir>` 多层目录、图片按 blob SHA 转存复用 OSS、Redis 分布式锁及增量自动发布联动 RAG。
- 全栈 8 轮系统加固与独立深度复审闭环：覆盖凭据加密存储（`ENCRYPTION_KEY`）与 `api_tokens.token_index` 存量库自动升级、文件上传路由权限与 MIME 降级、SSE 保活与断连排干、飞书 WS 本地 fork 补丁优雅关闭、Widget 限频与 `TRUST_PROXY` 可信代理、`rag_jobs` 退避与僵尸回收、pgvector < 0.8 `SAVEPOINT` 降级、投稿审批原子守卫与回退、前台增量 Markdown 渲染稳定性以及 Next.js `16.4.6` 依赖安全升级（详细清单见 `docs/plans/hardening-iteration.md`）。
- 文档、部署与发布链路更新：统一默认分支说明为 `main` 与版本 `FV2.6.19.2111`，修复 `Dockerfile` 构建与 `TRUST_PROXY` 变量透传，`backup.sh` 纳入 GitHub Release 发布包（`release.yml`），升级 CI Go `1.26` / Node `22` 并随 `FV*` tag 自动推送 `:latest` 镜像标签。

## 追加记录（2026-11-10，发布 FV2.6.18.2111）
- 版本号：`FV2.6.18.2111`。
- 上游同步与安全加固：
  - 合入上游 SSRF 防御（严格封禁私有/回环/保留/链路本地 IP 地址）、图片 MIME 与 Magic Bytes 安全校验、Sitemap XML 实体注入转义防御。
  - 修复 RAG 重建任务并发竞争与防重幂等锁，保障多副本及高并发场景下任务状态一致性。
- 依赖高危漏洞清零（Google OSV 扫描全面合规）：
  - 前台应用升级至 Next.js 16.4.1，彻底修复 CVE-2025-29927、CVE-2025-29928、CVE-2025-55182 等所有已知依赖漏洞。
  - 后端升级 Echo v4.16.1、gRPC 1.83.2、golang.org/x/crypto 等安全补丁版本。
- 前端管理后台 Bug 修复：
  - 修复在 React 19 / Vite 打包环境下点击「系统配置」时由于 CommonJS 模块导出嵌套导致的 `Minified React error #130` 报错。
  - 为 `LottieIcon`、`EmojiPicker`、`ReactDiffViewer` 等组件增加 ESM/CJS interop 兼容与运行时防御降级。

## 追加记录（2026-09-09，发布 FV2.6.17.2111）
- 版本号：`FV2.6.17.2111`。
- 默认 5 容器精简栈、去掉 NATS、移除不可用的 Anydoc 导入，并提供 GitHub Release 一键安装包。

## 追加记录（2026-09-09，GitHub Release 一键安装包）
- 新增 `docs/deploy/install.sh`：检测 Docker、下载发布包、生成密钥、询问 OSS、调用 `quickstart.sh`。
- 打 `FV*` / `v*` 标签时，`.github/workflows/release.yml` 把 `install.sh` 与 `pandawiki-deploy.tar.gz` 挂到 GitHub Release。
- 推荐安装：`curl -fsSL https://github.com/MaydayV/PandaWiki/releases/latest/download/install.sh | bash`。

## 追加记录（2026-09-09，去掉 NATS 与无用运行时）
- 默认编排改为 **5 容器**：Caddy + Postgres + Redis + API + App。
- 删除 NATS 容器、API 启动时的 NATS 连接、JetStream 向量任务通道。
- 文档学习只走 `rag_jobs` 表。
- 原生部署去掉 NATS / MinIO，对象存储与 Docker 一样走 `.env` 中的 OSS。
- 删除已无引用的 Raglite 客户端 `sdk/rag`。
- 精简栈不含 crawler 服务，已移除 URL/飞书/离线文件等导入入口（后台菜单与 `/api/v1/crawler`），避免留下不可用功能。

## 追加记录（2026-09-09，上游 v3.86.5–v3.87.1 选择性合并）
- 已合入：
  - 评论删除按知识库范围鉴权（此前已 cherry-pick）。
  - 机器人更新校验：免费档位比较前把空 Prompt 归一成默认提示词，避免误报权限拒绝；并补齐 `WechatServiceLogo` 变更校验。
- 刻意保留：
  - 乘风版在 `AllowAdvancedBot=true` 时仍自动填充默认 Prompt（上游 v3.87.1 删掉了这条）。
  - 不改 README star-history 图（乘风版 README 已按精简部署重写）。
- 明确拒绝：
  - 原项目在线/离线授权（#1828、`LicenseMode`、`backend/pro` 子模块）。乘风版无授权、全量开源，不引入原项目授权体系。
  - Raglite / Qdrant / MinIO / 独立 Consumer 相关改动。
- 按乘风版实现上游未合入 PR #1818：
  - 新增 `GET /api/v1/node/export`，支持 Markdown / HTML。
  - HTML↔Markdown 复用现有转换器，不用上游的字符串替换。
  - 目录节点拒绝导出；文件名做非法字符清理；HTML 导出包成完整文档。
  - 管理端编辑器仍用当前编辑内容导出（含未保存改动）；本接口导出已落库内容。

## 追加记录（2026-08-13，stack-slim 默认 OSS 对象存储）
- 部署精简：
  - 默认 compose 6 容器（Caddy + Postgres + Redis + NATS + API + App）；已移除 MinIO/Qdrant/Raglite 及 legacy profile。
  - 附件/图片走阿里云 OSS（S3 兼容 API）。
- 配置：
  - `S3_*` 与 `S3_PUBLIC_BASE_URL`；App `STATIC_FILE_TARGET` 指向 API。
- 清理：
  - 删除 Raglite 实现（`store/rag/ct.go`）、独立 Consumer 进程与 compose legacy 服务。
