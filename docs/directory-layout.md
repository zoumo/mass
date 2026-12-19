# Repository directory layout

MASS keeps repository-wide contracts and cross-component checks at the root.
Each independently owned component keeps its implementation, private code,
tests, and documentation together.

## Component layout

Go components use this shape where applicable.

```text
<component>/
├── pkg/       # stable packages used by other components or commands
├── internal/  # implementation private to the component
├── tests/     # component-owned test layers and test data
└── docs/      # component-owned documentation and ADRs
```

`massd` and `superagent` are top-level product components. Superagent's Core,
Triggers, and Exporter are modules inside the Superagent product area and keep
their own `pkg`, `internal`, `tests`, and `docs` boundaries as they are
reorganized.

The existing test-layer names remain meaningful and stable. They are
`acceptance`, `component`, `componentintegration`, `performance`, `system`,
`systemintegration`, and `testdata`.

## Shared code

The root `internal/` directory is reserved for production code with verified
consumers in more than one top-level component. Component-specific fixtures,
recording tools, and test peers belong to the component that owns them.

## mise tasks

The root `mise.toml` owns shared tools, repository-wide formatting,
cross-component checks, and release gates. `massd/mise.toml` and
`superagent/mise.toml` own build, test, recording, and acceptance tasks for
their component where those workflows exist. Formatting remains a root-wide
task.
