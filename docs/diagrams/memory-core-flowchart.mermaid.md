```mermaid
graph TD
    A[Memory Core Plugin] --> B[V1 Entry<br/>src/index.ts]
    A --> C[V2 Entry<br/>src/server.ts]
    
    B --> D[Hooks<br/>src/hooks.ts]
    C --> E[V2 Hooks<br/>src/v2-hooks.ts]
    
    D --> F[Hook Core<br/>src/hook-core.ts]
    E --> F
    
    F --> G[Runtime<br/>src/runtime.ts]
    F --> H[Tools<br/>src/tools.ts]
    
    G --> I[Memory Daemon]
    H --> I
    
    style A fill:#a5d8ff,stroke:#4a9eed
    style B fill:#b2f2bb,stroke:#22c55e
    style C fill:#fbbf24,stroke:#f59e0b
    style D fill:#fbbf24,stroke:#f59e0b
    style E fill:#fbbf24,stroke:#f59e0b
    style F fill:#c084fc,stroke:#a855f7
    style G fill:#f87171,stroke:#ef4444
    style H fill:#f87171,stroke:#ef4444
    style I fill:#6b7280,stroke:#374151
```