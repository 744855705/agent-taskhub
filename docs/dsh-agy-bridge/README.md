# dsh-agy-bridge 参考研究（文章组说明）

> **性质**：外部开源项目研究笔记，供 TaskHub 架构与「打杂助手（Helper）」方案参考。  
> **来源仓库**：<https://github.com/HaGemi-11233/dsh-agy-bridge>（MIT License）  
> **本次阅读版本**：v0.4.1，commit `bb0cfa6230a742386014232ed5910528b254237d`（2026-12-25）  
> **本地下载位置**：`docs/refs/dsh-agy-bridge/`（仅本机参考，**已被 `.gitignore` 中的 `/docs/refs/` 忽略，不进入本仓库版本库**）  
> **整理日期**：2026-12-26

## 说明文件用途

按照约定，这个仓库的源码**只下载到本地供阅读参考，不提交进本 Git 仓库**。本目录下只保留说明和整理后的研究文章；如果后续还需要查看源码，可自行重新下载到任意位置：

```bash
git clone --depth 1 https://github.com/HaGemi-11233/dsh-agy-bridge.git docs/refs/dsh-agy-bridge
```

`docs/refs/` 已加入 `.gitignore`，因此重新下载也不会被本仓库跟踪。

## 文章目录

| 文档 | 内容 |
|---|---|
| [01-architecture.md](./01-architecture.md) | 项目定位、总体架构、仓库结构、双端通信协议、主要模块、数据落盘与执行流程 |
| [02-mechanisms-and-quality.md](./02-mechanisms-and-quality.md) | 路由与模型分层、上下文/Token 经济学、并行分块与验收门禁、权限安全、可观测性与证据体系 |
| [03-usage.md](./03-usage.md) | 安装/卸载、配置设置、工具清单、典型工作流、排障方法 |
| [04-lessons-for-taskhub.md](./04-lessons-for-taskhub.md) | 与 Agent-TaskHub 的对应关系、可提炼经验、差异与对 `HELPER_TOOL_DRAFT.md` 的具体补充建议 |

## 一句话总结

**dsh-agy-bridge 是一个把「强模型做规划和审查、便宜模型做执行与取证」做成双向 MCP/HTTP 工具桥的成熟参考实现。** 它的定位、选型方式（执行器/模型/推理强度分层）、权限隔离、上下文压缩、证据化交接与验收熔断设计，和 TaskHub 正在讨论的「执行器侧便宜模型打杂工具」高度同构；但它本身是一个面向 Antigravity + DeepSeek Harness 的重型双端代理桥，不能直接照搬，更适合作为设计约束、边界清单和评测方法的参考。

## 研究边界

- 本文基于上述固定 commit 的源码、文档与测试目录整理，不对上游后续版本变化负责。
- 上游 README 与 `evidence/` 中的量化指标由上游项目提供并带有明确证据分级与局限性披露；本文只做转述与分析，不把它们当作 TaskHub 的实测结论。
- 本次未修改 TaskHub 任何业务代码，仅新增研究文档与 `.gitignore` 忽略项。
