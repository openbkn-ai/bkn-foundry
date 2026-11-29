# Infra

[中文](README.zh.md) | English

Infrastructure services that provide foundational capabilities for the BKN Foundry.

## Services

| Service | Description | Language | Version |
|---------|-------------|----------|---------|
| [oss-gateway-backend](oss-gateway-backend/) | Unified object storage gateway (Alibaba Cloud OSS, Huawei Cloud OBS, Ceph S3) | Go | — |
| [mf-model-manager](mf-model-manager/) | Model Factory — model lifecycle management and Kafka consumer | Python | see `mf-model-manager/VERSION` |
| [mf-model-api](mf-model-api/) | Model Factory — LLM/SLM API gateway | Python | — |

## Architecture

```
infra/
├── oss-gateway-backend/      # Object storage gateway
│   ├── internal/               # Business logic
│   ├── pkg/                    # Shared packages
│   ├── charts/                 # Helm chart
│   └── migrations/             # DB migrations
├── mf-model-manager/         # Model lifecycle manager
│   ├── app/                    # Application code
│   ├── charts/                 # Helm chart
│   └── migrations/             # DB migrations
└── mf-model-api/             # Model API service
    ├── app/                    # Application code
    └── charts/                 # Helm chart
```

## Development

Each service can be built and deployed independently. See individual service READMEs for setup instructions:

- **oss-gateway-backend**: API docs in [oss-gateway-backend/README.md](oss-gateway-backend/README.md)
- **mf-model-manager**: Setup in [mf-model-manager/README.md](mf-model-manager/README.md)
- **mf-model-api**: Setup in [mf-model-api/README.md](mf-model-api/README.md)
