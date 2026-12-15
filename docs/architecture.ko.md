# cell-mcp 아키텍처

[English](architecture.md) | 한국어

[← README로 돌아가기](../README.ko.md)

인터랙티브 다이어그램은 [architecture.html](architecture.html) 을 브라우저로 열어 확인할 수 있습니다.

## 전체 구조

```mermaid
flowchart TD
    C["Upstream Clients<br/>(Antigravity, Claude, Cursor, Web UI, Peer Cell)"]
    C -->|"stdio / Streamable HTTP (/mcp) / Legacy SSE (/sse)"| M

    subgraph BIN["cell-mcp (Single Go Binary)"]
        M["Cell Membrane<br/>Bearer Auth · X-Cell-Hops Loop Guard · /api/v1/register · Web Dashboard (/)"]
        M --> R["Semantic Router<br/>BM25 + 3-gram<br/>direct / auto(50+) / meta / semantic"]
        M --> DP["Zero-Copy Data Plane<br/>cell-ref:// · LRU+TTL · SHA-256<br/>inspect / transform / pipe"]
        M --> D["Auto-Discovery (8 Providers)<br/>Local(3s)+LAN(/24) · Docker(Auto-Probe/WSL)<br/>mDNS(HMAC) · File/Plugin · mcp.json · Push API"]
        R --> O["Organelle Supervisors<br/>Per-server Goroutine · Circuit Breaker · Ping · Backoff Restart"]
        DP --> O
        D --> O
    end

    O -->|stdio| S1["Local MCP / mcp.json"]
    O -->|"HTTP / SSE / docker exec"| S2["Docker / WSL Containers"]
    O -->|"HTTP / SSE"| S3["LAN MCP Servers"]
    O -->|"HTTP + X-Cell-Hops"| S4["Peer cell-mcp Nodes"]
```

## Zero-Copy Data Plane 동작 흐름

기존 MCP는 도구 A의 출력이 무조건 LLM 컨텍스트를 통과해 도구 B로 넘어갑니다. `cell-mcp`는 임계치(기본 4KB) 이상 출력을 메모리에 잡아두고 LLM에는 핸들과 구조 요약만 넘깁니다.

```mermaid
sequenceDiagram
    participant LLM as LLM Client
    participant GW as cell-mcp (Data Plane)
    participant A as MCP A (bigdata)
    participant B as MCP B (summarize)

    LLM->>GW: call bigdata__generate_dataset(rows=3000)
    GW->>A: generate_dataset(rows=3000)
    A-->>GW: 476,008 bytes JSON (3,000 rows)
    Note over GW: LRU 저장 + SHA-256 계산 + 스키마/샘플 추출
    GW-->>LLM: Handle Card (~900B, ref="cell-ref://dd192a8e66")

    LLM->>GW: call cell__ref_transform(ref, region=="KR", sort_by="revenue")
    Note over GW: 게이트웨이 내부 결정론적 필터링 (LLM 토큰 0)
    GW-->>LLM: New Handle ("cell-ref://8b8a2a7601", 750 rows)

    LLM->>GW: call bigdata__summarize_dataset(rows="cell-ref://8b8a2a7601")
    Note over GW: 대상 InputSchema(array) 확인 후 원본 JSON 직접 주입
    GW->>B: summarize_dataset(rows=[...750 rows raw JSON...])
    B-->>GW: {"row_count": 750, "total_revenue": 36686000}
    GW-->>LLM: {"row_count": 750, "total_revenue": 36686000}
```

실측 기준(3,000행, 476KB JSON 생성 → 무결성 해시 검증 → 전체 집계 → KR 필터링 → 필터 집계):
- LLM 수신 크기: `476,008 B` → `~900 B` (약 99.8% 감소)
- Zero-Copy 직결 전송: `1.07 MB` (4회), 절감 추정 토큰: `416,277 tokens`
- 원본 대조: `SHA-256` 비트 단위 100% 일치

**"절감 토큰"을 세는 방식.** 바이트 수치는 실측값입니다. 토큰 수치(`/status`의 `estimated_tokens_saved`와 대시보드)는 4바이트를 1토큰으로 잡은 추정치이고, 서로 겹치지 않는 두 시점에서 셉니다.

- **결과를 스필할 때**: 원본 크기에서 핸들 카드 크기를 뺀 값. 모델이 읽지 않아도 된 입력 토큰입니다.
- **핸들을 다른 도구의 인자로 해석할 때**: 해석된 크기. 데이터를 넘기려고 모델이 직접 써야 했을 출력 토큰입니다.

그래서 같은 데이터가 스필할 때 한 번, 도구에 넘길 때마다 한 번씩 더 집계될 수 있습니다. 실제 토큰 수는 클라이언트 토크나이저와 내용에 따라 달라집니다.

## 디렉토리 구조

```text
cell-mcp/
├── cmd/
│   ├── cell-mcp/          # 메인 CLI 바이너리
│   └── mock-mcp/          # 테스트 및 대용량 Zero-Copy 데모용 Mock MCP 서버
├── docs/
│   ├── architecture.md    # 이 문서
│   └── architecture.html  # 인터랙티브 아키텍처 다이어그램
├── configs/
│   └── cell.example.yaml  # 전체 옵션 예시 설정 파일
└── internal/
    ├── cell/              # Cell 오케스트레이터, Organelle 감독자, 대사/Zero-Copy 브릿지
    ├── config/            # YAML/JSON 파서, 환경변수 치환, 기본값/검증
    ├── dataplane/         # Zero-Copy LRU+TTL 저장소, 프로파일러, 스키마 인식 역참조, 변환기
    ├── discovery/         # Static, FileWatch, PluginDir, MCPJSON, Docker, PortScan, Push, mDNS
    ├── health/            # Circuit Breaker, 지수 백오프
    ├── membrane/          # 상위/하위 트랜스포트, REST 제어 API, 내장 웹 UI
    ├── mesh/              # RFC 6762 mDNS 코덱/브로드캐스터, HMAC 증명, 전이적 Hop 가드
    ├── protocol/          # 네임스페이스 코덱 ({server}__{name}, cell://{server}/resource?uri=...)
    └── registry/          # 도구/리소스/프롬프트 카탈로그, BM25+3-gram 시맨틱 라우터
```
