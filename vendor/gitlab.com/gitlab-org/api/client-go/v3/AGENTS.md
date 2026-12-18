# AI Agent Guidelines for GitLab client-go

This document provides comprehensive guidelines for AI agents working with the GitLab client-go repository. It covers development practices, testing requirements, code formatting, API alignment, and code generation procedures.

## Repository Overview

The GitLab client-go is a Go client library for the GitLab API, enabling Go programs to interact with GitLab in a simple and uniform way. The repository follows strict Go best practices and maintains close alignment with GitLab's official API documentation.

## Development Workflow

### Prerequisites

When asked to modify code, read CONTRIBUTING.md and README.md for examples and formatting instructions. Where the 
instructions in CONTRIBUTING.md and README.md conflict with information in AGENTS.md, prefer the instructions in 
CONTRIBUTING.md and README.md over the instructions in AGENTS.md

When asked to perform analysis on the codebase instead of changing code, skipping the read of CONTRIBUTING.md and README.md
is allowed and preferred, since understanding contributing guidelines is not required to perform analysis.

### Required Tools

- **Go** - Use the version specified in go.mod
- **gofumpt** - Code formatter
- **golangci-lint** - Linting tool
- **buf** - Protocol buffer tools for code generation
- **gomock** - Mock generation

### Running Tests

```bash
# Run all tests with race detection
mise exec -- make test

# Run the complete reviewable process (includes tests)
mise exec -- make reviewable
```

### Test Patterns

- Tests are parallelized using `t.Parallel()`
- Mock HTTP handlers are used for API testing
- Test data is stored in `testdata/` directory
- Each service method should have corresponding test coverage
  - **CRITICAL** - When fixing bugs or creating new features, ensure new test scenarios are added to cover the new logic.
- When writing a test, write Gherkin comments in-line with the test to make the tests easier to read. This means adding GIVEN/WHEN/THEN comments in tests.
- All tests use the `testing` package with `testify/assert`

Do not use `reflect.DeepEqual` in tests, use testify instead. 

```go
// This is an example of the incorrect test setup
want := &MyStruct{
		MyField: "Meow Kitty"
}
if !reflect.DeepEqual(want, otherStruct) {
    t.Errorf("MyStruct returned %+v, want %+v", otherStruct, want)
}

// Instead, use this
want := &MyStruct{
		MyField: "Meow Kitty"
}
assert.Equal(t, want, otherStruct)
```

### Test Structure Example

```go
func TestGetUser(t *testing.T) {
    t.Parallel()
    mux, client := setup(t)

    path := "/api/v4/users/1"
    mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
        testMethod(t, r, http.MethodGet)
        mustWriteHTTPResponse(t, w, "testdata/get_user.json")
    })

    user, _, err := client.Users.GetUser(1, &GetUserOptions{})
    assert.NoError(t, err)
    // ... assertions
}
```

### Test Scenarios and Coverage

Write one `Test*` function per scenario. Do not chain distinct scenarios
(success, invalid ID, request-option error, 404) in one function, and do not use
table-driven loops for them. A failed `require` in a chained test hides later
cases, and `go test -run` cannot isolate them. Follow the split already used in
the file, except for subtests: write each new scenario as a standalone `Test*`
function (for example `TestCallbackServer_GetToken_CanceledContext`), even if
the file's existing tests use `t.Run`. Do not add another `t.Run` to an
existing test, and do not convert the existing subtests unless asked.

Assertions must exercise the new code path:

- Send every new field in create and update tests, so a wrong struct tag is
  caught. Include the field in list and get fixtures too.
- Cover both marshal and unmarshal when a type is used in both directions.
- Decode into the type that owns the new field. A test that decodes into a
  sibling type with a same-named field passes without the change. Check that
  the test fails if the new field is removed.
- Use inputs that the code transforms (for example, path values that
  `PathEscape` changes, like `my-org/my-group`), not trivial ones.
- Test boundaries: zero, negative, overflow and out-of-range values.
- When decoding JSON, cover `null` elements and the difference between an
  omitted, `null` and empty (`[]`) value. Reject invalid elements (for
  example, `null` in an ID list) instead of silently decoding them to a zero
  value. Decode once and validate the result, rather than unmarshaling the
  same data twice.
- Do not hide a case table inside a shared helper. If a helper is needed, limit
  it to server setup and request recording. Keep each test's table in the test
  function.
- When code accepts several input forms (for example, a header as seconds or
  as an HTTP date), cover each form or document the gap.
- Add a test for every new error path, including JSON error responses and
  GraphQL errors.

## Code Formatting and Linting

### Formatting

The project uses `gofumpt` for code formatting:

```bash
# Format all Go files
mise exec -- make fmt
```

**Formatting Rules:**
- Line width for comments: < 80 characters
- Line width for code: < 100 characters (where sensible)
- Use `gofumpt` for consistent formatting
- Follow Go best practices

### Linting

```bash
# Run all linters
mise exec -- make lint
```

**Linting Configuration:**
- Uses `golangci-lint` with custom configuration in `.golangci.yml`
- Enabled linters: asciicheck, dogsled, dupword, errorlint, goconst, misspell, 
  nakedret, nolintlint, revive, staticcheck, testifylint, unconvert, 
  usestdlibvars, whitespace
- Excludes generated files and examples directory

## Mock generation

This repository uses gomock to generate testing structs, which are in the `testing/` folder. These need to be kept up-to-date with function signatures so the Service implementations match the interfaces that have generated mocks.

### Available Generation Commands

```bash
# Generate all code (protobuf, mocks, testing client)
mise exec -- make generate

# Clean generated files
mise exec -- make clean
```

### Generation Scripts

1. **`scripts/generate_testing_client.sh`** - Generates testing client with mocks
2. **`scripts/generate_mock_api.sh`** - Generates mock interfaces for all services
3. **`scripts/generate_service_interface_map.sh`** - Generates service interface mapping

### When to Regenerate

- After adding new service interfaces
- After modifying existing interfaces
- Before committing changes
- When mock generation fails

## Function Comment Formatting

### Required Comment Structure

Every public function, type, and method must have properly formatted comments:

```go
// FunctionName performs a specific action with the given parameters.
//
// GitLab API docs: https://docs.gitlab.com/api/endpoint/
func (s *ServiceName) FunctionName(param Type, opt *Options, options ...RequestOptionFunc) (*ReturnType, *Response, error) {
    // Implementation
}
```

### Comment Guidelines

1. **Function Comments:**
   - Start with function name (no "The" or "This function")
   - Use present tense ("performs", "returns", "creates")
   - Keep under 80 characters per line
   - Include GitLab API documentation link

2. **Type Comments:**
   - Start with type name
   - Describe the purpose and usage
   - Include GitLab API documentation link

3. **Struct Field Comments:**
   - Use `json:"field_name"` tags
   - Include `url:"field_name,omitempty"` for query parameters
   - Document complex fields

### GitLab API Documentation Alignment

**CRITICAL: All code must align with GitLab's official API documentation.**

#### API Documentation References

Every function must reference the corresponding GitLab API documentation:

```go
// GitLab API docs: https://docs.gitlab.com/api/users/
// GitLab API docs: https://docs.gitlab.com/api/projects/#list-all-projects
// GitLab API docs: https://docs.gitlab.com/api/commits/#get-the-diff-of-a-commit
```

#### GraphQL Documentation Links

Link GraphQL operations to the specific reference page, not the `reference/`
index anchor. Use `.../api/graphql/reference/mutations/#name` for mutations,
`.../objects/#name` for objects and `.../enums/#name` for enums. When you
touch a file, make the links in it consistent with this style.

#### Field Ordering

Struct fields and methods should be ordered to match the GitLab API documentation:

```go
type CreateProjectOptions struct {
    Name                     *string `url:"name,omitempty" json:"name,omitempty"`
    Description              *string `url:"description,omitempty" json:"description,omitempty"`
    Visibility               *VisibilityValue `url:"visibility,omitempty" json:"visibility,omitempty"`
    // ... other fields in API documentation order
}
```

#### Match the Documented API

- Only add fields and options that are documented in the public GitLab API
  docs, or are explicitly documented as experimental. Do not add undocumented
  attributes. If the docs are missing the attribute, open a docs MR first and
  link it.
- Compare the struct against the docs for documented attributes it lacks.
- Check request and response separately. Add a field to a response struct
  only if it is in the documented response (entity), not just in the request
  parameters. Add a field to an options struct only if it is a documented
  request parameter. Note when an endpoint is only available on self-managed
  or Dedicated instances.
- Mark fields that the docs call experimental as experimental in the comment.
- Note whether an endpoint or field is CE or EE only.
- Verify that each docs URL and `#anchor` points to the correct section.

#### Parameter Validation

- Use `any` type for project/group IDs to support both int64 and string. 
- Implement proper parameter parsing with `parseID()` function
- Validate required parameters before making API calls

## Code Structure and Patterns

### Service Structure

Each GitLab API service follows this pattern:

```go
type (
    ServiceNameInterface interface {
        MethodName(opt *MethodOptions, options ...RequestOptionFunc) (*ReturnType, *Response, error)
        // ... other methods
    }

    // ServiceName handles communication with the service related methods
    // of the GitLab API.
    //
    // GitLab API docs: https://docs.gitlab.com/api/service/
    ServiceName struct {
        client *Client
    }
)

var _ ServiceNameInterface = (*ServiceName)(nil)
```

### Request Options Pattern

All API methods should accept `options ...RequestOptionFunc`:

```go
func (s *ServiceName) MethodName(opt *MethodOptions, options ...RequestOptionFunc) (*ReturnType, *Response, error) {
    project, err := parseID(pid)
    if err != nil {
        return nil, nil, err
    }
    
    u := fmt.Sprintf("projects/%s/endpoint", PathEscape(project))
    
    req, err := s.client.NewRequest(http.MethodGet, u, opt, options)
    if err != nil {
        return nil, nil, err
    }
    
    var result *ReturnType
    resp, err := s.client.Do(req, &result)
    if err != nil {
        return nil, resp, err
    }
    
    return result, resp, nil
}
```

### Error Handling

- Always return `(*Type, *Response, error)` tuple
- Use `PathEscape()` for URL path parameters
- Use `url.PathEscape()` for query parameters
- Handle `parseID()` errors for project/group IDs

### Type Usage

- Do not use `interface{}`, use the `any` alias instead!
- Do not use `int`, use `int64` instead! This applies to both slices and maps.

### Backward Compatibility

Do not silently change default behavior for existing callers (error values,
retry or blocking behavior, response handling).

- Add an opt-in option instead of changing the default.
- Keep existing error matching working (for example, `errors.Is` against an
  existing sentinel error). Add `Unwrap` to new error types, like sibling
  errors.
- In the option or deprecation comment, name the major version plan, such as
  "opt-in now, default in the next major release".
- When a new method or field replaces an existing one (for example, a
  `WithResult` variant that returns data the old method dropped), add the
  replacement and mark the old one `Deprecated:` in the same MR, on the
  interface and the method. Name the replacement and the major version that
  merges them. Do not leave a deprecation with nothing to migrate to. The
  merge itself is a separate MR against the next major release.
- Call out behavior changes in the MR description so release notes include
  them. Use a `feat` title (not `fix`) for user-visible behavior changes.
  List indirect callers too. For example, a change to the shared upload
  encoder also changes `ImportFromFile` and its `OverrideParams`.
- When fixing a bug in a struct tag, encoder or helper, search for sibling
  fields and callers with the same pattern. Fix them in the same MR if it
  stays small, or name them in the MR description as a follow-up.
- Refactors must not change behavior. Do not mutate a slice or map the caller
  passed in (for example, `slices.Sort(opt.Field)` instead of sorting a
  `slices.Clone`). It reorders the caller's data and races when options are
  shared between goroutines.
- When changing a helper signature or a documented pattern, update the docs
  that show it (for example, `docs/guides/AddingAPISupport.md`).
- When a change widens what existing error helpers match (for example,
  `Unwrap` exposing `StatusCode` for more HTTP failures), say so in the MR
  description.

### GitLab Version Compatibility

Do not break callers on older GitLab versions. As a rule of thumb, support the
previous major GitLab release and later. Older versions may require an upgrade.

- Check when a field, argument or endpoint was introduced in GitLab.
- GraphQL rejects a query that selects a field the server does not know. Do
  not add a field that is newer than the supported versions to a default
  selection set or shared response template (for example `workItemTemplate`),
  because every list, get, create and update call then fails on older
  servers. Make the field opt-in (for example through `RequiredFields`) or
  limit the change to REST.
- Send a new request argument only when the caller sets it (a pointer with
  `omitempty`), so older servers never see it.

### Naming and Idioms

- Follow the naming and patterns already used in the same file and its
  siblings, including spelling and capitalization of identifiers.
- Name helpers positively. Avoid helpers that are only used negated; add the
  positive form instead (for example, `isNonNilOptions` over `!isNilOptions`).
- Do not use the deprecated `Ptr(...)` in new code or tests. Use `new(...)`.
- Register new API path templates with `route()` from `route.go`.

## Pre-commit Checklist

**CRITICAL: Tests MUST be run for every build or code modification.**
**CRITICAL: Linting MUST pass for every build or code modification.**
**CRITICAL: Mock generation should be run any time function signatures change**

You can accomplish all three of these by running `mise exec -- make reviewable`, which will do:

1. `mise exec -- make setup` - Install dependencies
2. `mise exec -- make generate` - Generate required code
3. `mise exec -- make fmt` - Format code
4. `mise exec -- make lint` - Run linters
5. `mise exec -- make test` - Run tests

## Code Generation Guidelines

### When Adding New Services

1. Create the service file (e.g., `new_service.go`)
2. Define the interface and struct following the established pattern
3. Implement all methods with proper error handling
4. Add comprehensive tests in `new_service_test.go`
5. Run `mise exec -- make generate` to update mocks and testing client
6. Ensure all tests pass with `mise exec -- make test`

### Mock Generation

The repository uses `gomock` for generating mocks:

```bash
# Generate mocks for all interfaces
mise exec -- make generate
```

Mocks are automatically generated in the `testing/` package and should not be manually edited.

## File Organization

### Service Files

- One service per file (e.g., `users.go`, `projects.go`)
- Corresponding test file (e.g., `users_test.go`)
- Interface definition at the top of the file
- Service struct and implementation below

### Generated Files

- `testing/*_mock.go` - Generated mock files
- `testing/*_generated.go` - Generated testing client files
- `*_generated_test.go` - Generated test files

**Never edit generated files manually.**

## Common Patterns and Best Practices

### Pointer Usage

Use pointers for optional fields in structs:

```go
type CreateUserOptions struct {
    Name     *string `url:"name,omitempty" json:"name,omitempty"`
    Email    *string `url:"email,omitempty" json:"email,omitempty"`
    Username *string `url:"username,omitempty" json:"username,omitempty"`
}
```

Response structs normally use non-pointer fields. Use a pointer when the zero
value is meaningful and must be told apart from "not returned" (for example,
a field the caller can leave out of `ReturnedFields`, or a value such as a
lock version that is passed back in a later update). A plain `0` would
otherwise cause a false conflict.

### Slice Fields

Do not use a pointer to a slice (`*[]*T` or `*[]T`) for struct fields or
parameters. Use a plain slice (`[]*T` or `[]T`) instead. A pointer to a slice
forces callers to write `&[]*T{...}` and is easy to dereference without a nil
check, which can panic.

A nil slice already means "unset". If the API needs to tell "unset" apart from
"set to an empty list" (for example, to clear a list), use the `omitzero` JSON
option. With `omitempty`, an empty slice is dropped just like a nil one:

```go
// Bad
type UpdateHookOptions struct {
    CustomHeaders *[]*HookCustomHeader `url:"custom_headers,omitempty" json:"custom_headers,omitempty"`
}

// Good
type UpdateHookOptions struct {
    CustomHeaders []*HookCustomHeader `url:"custom_headers,omitempty" json:"custom_headers,omitzero"`
}
```

| Value | `json:",omitempty"` | `json:",omitzero"` |
| ----- | ------------------- | ------------------ |
| `nil` | omitted | omitted |
| `[]*T{}` | omitted | `[]` |
| `[]*T{...}` | `[...]` | `[...]` |

Query parameters (`GET` requests, encoded with `go-querystring`) always drop
empty slices, so an explicit empty list can only be sent in a JSON body.

Existing `*[]*T` fields are kept for backwards compatibility. Changing them is a
breaking change and is planned for the next major release.

### Time Handling

Use `*time.Time` for time fields and `ISOTime` for custom time types that only support year-month-day formatting:

```go
type User struct {
    CreatedAt *time.Time `json:"created_at"`
    LastActivityOn *ISOTime `json:"last_activity_on"`
}
```

### Response Handling

Always return the full response for pagination and metadata:

```go
users, resp, err := client.Users.ListUsers(&gitlab.ListUsersOptions{})
if err != nil {
    return err
}

// Access pagination info
fmt.Printf("Total pages: %d\n", resp.TotalPages)
```

## Troubleshooting

### Common Issues

1. **Tests failing after changes:**
   - Run `mise exec -- make generate` to update mocks
   - Check for linting errors with `mise exec -- make lint`
   - Ensure all imports are correct

2. **Linting errors:**
   - Run `mise exec -- make fmt` to fix formatting issues
   - Check `.golangci.yml` for specific rule configurations
   - Address any static analysis warnings

3. **Generation failures:**
   - Ensure all interfaces are properly defined
   - Check that service files follow the correct pattern
   - Verify that all required tools are installed

### Getting Help

- Check existing issues in the [issue tracker](https://gitlab.com/gitlab-org/api/client-go/-/issues)
- Review the [contributing guide](CONTRIBUTING.md)
- Examine similar implementations in the codebase
- Refer to [GitLab API documentation](https://docs.gitlab.com/ee/api/)

## Summary

When working with this repository:

1. **Always run tests** - `mise exec -- make test` is mandatory
2. **Follow formatting rules** - Use `gofumpt` and respect line limits
3. **Align with GitLab API docs** - Every function must reference official documentation
4. **Generate code when needed** - Run `mise exec -- make generate` after interface changes
5. **Use proper commenting** - Include GitLab API links and follow format guidelines
6. **Maintain consistency** - Follow established patterns and conventions
