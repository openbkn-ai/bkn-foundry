# Vega

Vega 是 OpenBKN 的数据虚拟化与物化服务。它通过目录管理数据源，用 Resource 表示可访问的数据，并提供元数据发现、数据查询和本地索引构建。

## 组件

- [Vega Backend](vega-backend/) 提供目录和资源管理、查询及索引构建服务。
- [Kafka Connect](kafka-connect/) 包含用于捕获源端数据变更的 Kafka Connect 镜像和 Helm Chart。

## 开发与部署

- 后端的 Go 版本以 [go.mod](vega-backend/server/go.mod) 为准。从仓库根目录运行 `make -C vega/vega-backend test` 执行单元测试。 [后端开发说明](vega-backend/README.md)
- OpenBKN 环境的安装流程见[安装与部署指南](../help/zh/install.md)。组件部署配置见 [Vega Backend Helm Chart](vega-backend/helm/vega-backend/) 和 [Kafka Connect Helm Chart](kafka-connect/helm/)。

## 文档

- [Vega 使用手册](../help/zh/manual/vega.md)
- [Vega OpenAPI](../docs/api/vega/README.md)
- [Resource 类型对照表](https://github.com/openbkn-ai/bkn-docs/blob/main/docs/foundry/vega/design/data-virtualization-and-materialization-overview.md#22-data-resource-%E6%95%B0%E6%8D%AE%E8%B5%84%E6%BA%90)
- [贡献指南](../rules/CONTRIBUTING.zh.md)

## 许可证

本仓库按文件适用不同许可证，以各文件的许可声明为准。 [许可证说明](../LICENSE) · [版权与归属](../NOTICE)
