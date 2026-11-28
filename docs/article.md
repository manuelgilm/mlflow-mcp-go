# Building an MCP server taught me more about interfaces than AI

I started this project with a fairly ordinary question: could I ask an AI assistant about my MLflow experiments without copying run IDs, hyperparameters, and metrics into a chat?

For example:

> Find the best runs by AUC, inspect their hyperparameters, and tell me what changed between the baseline and the best candidate.

MLflow already stores that information. What was missing was a useful interface between it and the assistant.

So I built [mlflow-mcp-go](https://github.com/manuelgilm/mlflow-mcp-go), a small MCP server in Go, using the official Go SDK. I used an AI coding assistant throughout the process, both to discuss the design and to help with implementation and tests.

That raised a question I kept coming back to: if an AI can generate the implementation, what is worth learning—or writing about—here?

Quite a lot, as it turns out. Getting a function written was rarely the hard part. Deciding what it should expose, what it should leave out, and how to know whether it actually worked took much more thought.

## Starting with questions, not endpoints

[MCP](https://modelcontextprotocol.io) gives applications a standard way to expose capabilities and context to AI clients. It doesn't decide which capabilities are useful. That part is still an interface-design problem.

My first constraint was that the server would be read-only. No launching training jobs, logging metrics, or promoting models. I wanted to understand the protocol before giving an agent the ability to change anything.

The initial tool surface ended up being three questions:

| Tool | Question |
| --- | --- |
| `list_experiments` | What experiments exist? |
| `search_runs` | Which runs match these conditions, or rank highest by this metric? |
| `get_run` | What happened in this particular run? |

This makes a useful workflow possible: discover an experiment, narrow down its runs, then inspect the interesting ones.

I could have exposed many more MLflow endpoints. But copying an API into a tool catalog isn't automatically helpful. It can leave the model doing the same work a human would do with the REST documentation, just through a different interface.

The rule I settled on was: start with a question someone actually wants answered, then design the tool around it.

## The architecture is deliberately boring

The server has two main packages. `internal/mlflow` is a plain HTTP client. It knows about MLflow requests and responses, but nothing about MCP. `internal/server` registers the tools, resources, and prompt, and shapes their output.

The data path looks like this:

```mermaid
sequenceDiagram
    autonumber
    participant A as Agent / MCP client
    box Go process
        participant S as internal/server
        participant C as internal/mlflow
    end
    participant M as MLflow tracking server

    A->>S: tools/call get_run(run_id), over stdio
    S->>C: GetRun(ctx, runID)
    C->>M: HTTP GET runs/get
    alt Run exists
        M-->>C: Run JSON
        C-->>S: Typed Run
        S-->>A: Shaped run summary
    else Run does not exist
        M-->>C: HTTP 404
        C-->>S: APIError
        S-->>A: Tool result with isError=true
    end
```

Keeping that boundary explicit helped me reason about failures. If a request uses the wrong HTTP method, that's a client problem. If a missing run becomes the wrong MCP response, that's an adapter problem. I don't need to debug both at once.

## What I mean by a tool budget

During the project, I started thinking about tools in terms of a budget. Not a hard protocol limit, but a set of costs.

There is the cost of describing a tool: its name, description, and input schema. Depending on the client, those definitions may be supplied to the model up front or discovered as needed.

There is the cost of choosing between tools. Several nearly identical tools require more explanation about when each one should be used. I haven't benchmarked selection accuracy, so I wouldn't claim a magic maximum number. But unnecessary overlap is still something worth avoiding.

And then there is the most visible cost: the result. Every field returned is something the client may put into the model's context.

That last one became especially relevant for `get_run`.

### Why not just return the JSON?

A raw MLflow run response contains useful information, but not all of it is useful for the question being asked. There are system tags, artifact locations, legacy identifiers, timestamps, and sometimes long configuration strings. For a first inspection, I usually want the status, hyperparameters, metric values, and enough context to identify the run. So the summary converts parameter and metric lists into keyed objects, formats timestamps, filters selected system tags, and clips long values with an explicit truncation marker.

Here's what one actually looks like:

```json
{
  "run_id": "b61a7217…",
  "run_name": "long-sweep",
  "experiment_id": "1",
  "status": "FINISHED",
  "started_at": "2026-11-16T06:21:04Z",
  "duration_seconds": 97.248,
  "params": {
    "model": "logreg",
    "lr": "0.02",
    "epochs": "100",
    "note": "xxxx… (1880 more chars)"
  },
  "metrics": {
    "auc":  { "value": 0.7496, "step": 499 },
    "f1":   { "value": 0.5996, "step": 499 },
    "loss": { "value": 1.2496, "step": 499 }
  },
  "tags": {
    "mlflow.user": "manuel-gil",
    "team": "ml-platform"
  }
}
```

Search results are smaller still: identity, status, timing, and metrics, without repeating every parameter and tag for every run.

In an exploratory measurement across six seeded runs, raw responses totalled about 12.8 KB versus about 2.4 KB for summaries—roughly an 81% reduction. That's **serialized bytes, not tokens**, and it's an exploratory observation rather than a tokenizer benchmark; a separate Go test covers the actual summarizer. It also doesn't imply that the summary collapses training history: `runs/get` already returns only the latest value per metric key, and the raw resource won't give you training curves either—metric history is a different endpoint this server doesn't expose yet.

## Tools, resources, and prompts aren't interchangeable

At first, having both `get_run` and `mlflow://runs/{run_id}` felt redundant. They return the same summary. Why keep both?

Because they support different interactions.

Tools give the model an invocable capability. Resources identify data by URI that a client can retrieve and attach as context. MCP describes resources as application-controlled; a user choosing an attachment is one common interface, not the only possible one.

The server also exposes `mlflow://runs/{run_id}/raw` for the unshaped `runs/get` response. That provides an explicit route to fields the summary omits.

Resources aren't “free,” though. Once their contents enter the conversation, they consume context too. They simply offer a different way to select that context.

The third primitive is a prompt: `compare-runs`. It accepts run IDs and an optional metric, then returns instructions to fetch the runs through `get_run` and report differences rather than restating everything.

The prompt doesn't run the comparison itself. The model still has to perform the tool calls and interpret the results. And a request to choose a winner needs care: a metric name alone doesn't establish whether higher is better, whether the evaluation datasets match, or whether a small delta matters.

That's a useful boundary to remember when calling this a “data science assistant.” It can help inspect tracked experiments. It doesn't turn incomplete experiment metadata into a justified scientific conclusion.

## The failure path taught me more than the happy path

One early mistake was calling `panic(err)` when a request failed. In a command-line experiment, a stack trace is inconvenient. In a stdio MCP server, it terminates the process the client depends on.

Another easy mistake was printing a startup message to stdout. With this transport, stdout isn't a console: it's the JSON-RPC channel. Diagnostics belong on stderr.

The error responses also differ by primitive. With the Go SDK, an ordinary error from a typed tool handler becomes a tool result with `isError: true`. Resource failures use protocol errors; a missing run needs a not-found mapping. For invalid prompt arguments, the handler explicitly returns an invalid-parameters error.

These distinctions matter. “This run doesn't exist” and “I couldn't reach MLflow” should not tell the client the same thing.

## Testing the conversation, not just the function

The client tests use Go's `httptest` package, so they don't require a live MLflow server.

For the MCP layer, I connected an SDK client and server through an in-memory transport. That lets a test make a real `tools/call` or `resources/read` request and inspect the response a client receives, including SDK behavior.

The most useful failure test follows this sequence:

1. Make the fake MLflow backend return an error.
2. Call a tool and check that it reports the failure correctly.
3. Make the backend healthy again.
4. Call through the **same MCP session** and confirm it succeeds.

The last step is the important one. Returning an error is only half the requirement. The server has to remain usable afterward.

I also tried a few manual mutations: swallowing a tool error, failing to forward a page token, and reporting a backend failure as “not found.” The relevant tests caught those changes.

The payload-size test, however, was too coarse to catch an individual tag-filtering change. That was a helpful reminder: different tests protect different properties. A small output isn't necessarily a correct output.

## Where it stands

The result is a functional local, read-only MCP server. It can connect to a reachable MLflow tracking server over HTTP or HTTPS, but it doesn't implement authentication. The MCP transport itself is stdio; remote HTTP hosting is separate work.

It has three tools, three resource URI forms, a comparison prompt, and tests for both successful requests and backend failures.

There are still limitations, including no metric-history access and an experiment listing currently limited to its first requested page. I would rather make those limits visible than describe it as a complete MLflow integration.

## What I took away

I don't think using AI made the coding irrelevant. It made getting an implementation less of a bottleneck, which left the interface decisions much more exposed.

What should the assistant be allowed to do? How much information does it need? What gets lost in a summary? How does the client distinguish bad input from an unavailable backend? What would convince me that the session survives a failure?

Those questions still needed answers, even when generating the next function was easy.

If you're building an MCP integration, I'd start small: pick a workflow you actually use, expose just enough to complete it, and spend some time making it fail on purpose. That's where this project became interesting for me.

The code is at [manuelgilm/mlflow-mcp-go](https://github.com/manuelgilm/mlflow-mcp-go). If you're building something similar or have thoughts on the design, hit reply. I read everything.


