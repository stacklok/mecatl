import { Code, ConnectError, createRouterTransport } from "@connectrpc/connect";
import { describe, expect, it } from "vitest";

import { HarnessService } from "../src/gen/mecatl/v1/harness_pb.js";
import {
  type Client,
  connect,
  createHttpTransport,
  ProtocolError,
  SESSION_ID_HEADER_NAME,
  ServerError,
  ServerFeature,
  SessionMode,
  TranscriptPointStatus,
} from "../src/index.js";

interface SeenCall {
  readonly affinity: string | null;
  readonly body?: unknown;
  readonly caller: string | null;
  readonly operation: string;
}

function terminal(runId: string) {
  return { event: { result: { stop: "end_turn", text: "done" }, runId, type: "result" } };
}

function sse(runId: string): Response {
  return new Response(
    `data: ${JSON.stringify({ result: { stop: "end_turn", text: "done" }, run_id: runId, type: "result" })}\n\n`,
    { headers: { "content-type": "text/event-stream" } },
  );
}

async function exercise(client: Client): Promise<void> {
  const requestOptions = { headers: { "x-caller": "kept" }, timeoutMs: 5_000 };
  const source = await client.sessions.create(
    {
      debugTargetSessionId: "session",
      mode: SessionMode.Default,
      modelId: "model",
      providerId: "provider",
    },
    requestOptions,
  );
  await client.sessions.get(source.id, requestOptions);
  await source.snapshot(requestOptions);
  await source.transcript(requestOptions);
  await source.rename("title", requestOptions);
  await source.setMode(SessionMode.Plan, requestOptions);
  await source.compact(requestOptions);
  await source.clear({ worktreeSelector: "clear-selector" }, requestOptions);
  await client.sessions.fork(
    source.id,
    {
      modelId: "fork-model",
      providerId: "fork-provider",
      reasoningEffort: "high",
      title: "fork title",
      worktreeSelector: "fork-selector",
    },
    requestOptions,
  );
  await (await source.run("prompt", {}, requestOptions)).result();
  await (await source.retry({}, requestOptions)).result();
  await source.close(requestOptions);
  await source.delete(requestOptions);
}

describe("session lifecycle transport parity", () => {
  it("both injected transports cover the lifecycle surface", async () => {
    const grpcSeen: SeenCall[] = [];
    const recordGrpc = (operation: string, context: { requestHeader: Headers }, body?: unknown) => {
      grpcSeen.push({
        affinity: context.requestHeader.get(SESSION_ID_HEADER_NAME),
        body,
        caller: context.requestHeader.get("x-caller"),
        operation,
      });
    };
    let grpcRun = 0;
    const grpcTransport = createRouterTransport((router) => {
      router.service(HarnessService, {
        clearSession: (request, context) => {
          recordGrpc("clear", context, request);
          return { sessionId: "cleared" };
        },
        closeSession: (request, context) => {
          recordGrpc("close", context, request);
          return {};
        },
        compactSession: (request, context) => {
          recordGrpc("compact", context, request);
          return { compacted: true };
        },
        createSession: (request, context) => {
          recordGrpc("create", context, request);
          return { sessionCapabilities: { image: true }, sessionId: "session" };
        },
        deleteSession: (request, context) => {
          recordGrpc("delete", context, request);
          return {};
        },
        forkSession: (request, context) => {
          recordGrpc("fork", context, request);
          return { sessionId: "forked" };
        },
        getCompatibilityInfo: () => ({ apiMajor: 2, capabilities: {}, features: ["server_info"] }),
        getSession: (request, context) => {
          recordGrpc("get", context, request);
          return {
            session: {
              mode: SessionMode.Default,
              sessionCapabilities: { image: true },
              sessionId: request.sessionId,
            },
          };
        },
        getSessionTranscript: (request, context) => {
          recordGrpc("transcript", context, request);
          return { complete: true, sessionId: request.sessionId };
        },
        renameSession: (request, context) => {
          recordGrpc("rename", context, request);
          return { session: { mode: SessionMode.Default, sessionId: request.sessionId } };
        },
        setMode: (request, context) => {
          recordGrpc("setMode", context, request);
          return { session: { mode: request.mode, sessionId: request.sessionId } };
        },
        converse: async function* (requests, context) {
          const start = await requests[Symbol.asyncIterator]().next();
          recordGrpc(start.value?.kind.case ?? "missing", context, start.value);
          grpcRun += 1;
          yield terminal(`grpc-${grpcRun}`);
        },
      });
    });
    const grpc = connect({ transport: grpcTransport, transportKind: "grpc" });
    await exercise(grpc);
    expect(grpcSeen.map((call) => call.operation)).toEqual([
      "create",
      "get",
      "get",
      "transcript",
      "rename",
      "setMode",
      "compact",
      "clear",
      "fork",
      "prompt",
      "retry",
      "close",
      "delete",
    ]);
    expect(grpcSeen.every((call) => call.caller === "kept")).toBe(true);
    expect(grpcSeen.every((call) => call.affinity === "session")).toBe(true);
    expect(grpcSeen.find((call) => call.operation === "clear")?.body).toMatchObject({
      worktreeSelector: "clear-selector",
    });
    expect(grpcSeen.find((call) => call.operation === "fork")?.body).toMatchObject({
      modelId: "fork-model",
      providerId: "fork-provider",
      reasoningEffort: "high",
      title: "fork title",
      worktreeSelector: "fork-selector",
    });
    await grpc.close();

    const httpSeen: SeenCall[] = [];
    let httpRun = 0;
    const httpTransport = createHttpTransport({
      baseUrl: "http://mecatl.test",
      fetch: async (input, init) => {
        const url = new URL(String(input));
        const path = url.pathname;
        const method = init?.method ?? "GET";
        if (path === "/v1/compatibility")
          return Response.json({ api_major: 2, capabilities: {}, features: ["server_info"] });
        const headers = new Headers(init?.headers);
        const body = init?.body === undefined ? undefined : JSON.parse(String(init.body));
        const operation =
          path === "/v1/sessions"
            ? "create"
            : path.endsWith("/transcript")
              ? "transcript"
              : path.endsWith("/rename")
                ? "rename"
                : path.endsWith("/mode")
                  ? "setMode"
                  : path.endsWith("/compact")
                    ? "compact"
                    : path.endsWith("/clear")
                      ? "clear"
                      : path.endsWith("/fork")
                        ? "fork"
                        : path.endsWith("/prompt")
                          ? "prompt"
                          : path.endsWith("/retry")
                            ? "retry"
                            : path.endsWith("/delete")
                              ? "delete"
                              : method === "DELETE"
                                ? "close"
                                : "get";
        httpSeen.push({
          affinity: headers.get(SESSION_ID_HEADER_NAME),
          body,
          caller: headers.get("x-caller"),
          operation,
        });
        if (operation === "create") {
          return Response.json(
            { session_capabilities: { image: true }, session_id: "session" },
            { status: 201 },
          );
        }
        if (operation === "get") {
          return Response.json({
            mode: "default",
            session_capabilities: { image: true },
            session_id: "session",
          });
        }
        if (operation === "transcript") {
          return Response.json({ complete: true, session_id: "session" });
        }
        if (operation === "rename") {
          return Response.json({ mode: "default", session_id: "session" });
        }
        if (operation === "setMode") {
          return Response.json({ mode: "plan", session_id: "session" });
        }
        if (operation === "compact") return Response.json({ compacted: true });
        if (operation === "clear") {
          return Response.json({ session_id: "cleared" }, { status: 201 });
        }
        if (operation === "fork") {
          return Response.json({ session_id: "forked" }, { status: 201 });
        }
        if (operation === "prompt" || operation === "retry") {
          httpRun += 1;
          return sse(`http-${httpRun}`);
        }
        return new Response(null, { status: 204 });
      },
    });
    const http = connect({ transport: httpTransport, transportKind: "http" });
    await exercise(http);
    expect(httpSeen.map((call) => call.operation)).toEqual([
      "create",
      "get",
      "get",
      "transcript",
      "rename",
      "setMode",
      "compact",
      "clear",
      "fork",
      "prompt",
      "retry",
      "close",
      "delete",
    ]);
    expect(httpSeen.every((call) => call.caller === "kept")).toBe(true);
    expect(httpSeen.every((call) => call.affinity === "session")).toBe(true);
    expect(httpSeen.find((call) => call.operation === "clear")?.body).toEqual({
      worktree_selector: "clear-selector",
    });
    expect(httpSeen.find((call) => call.operation === "fork")?.body).toEqual({
      model_id: "fork-model",
      provider_id: "fork-provider",
      reasoning_effort: "high",
      title: "fork title",
      worktree_selector: "fork-selector",
    });
    await http.close();
  });

  it("auto and yolo session modes round-trip over grpc", async () => {
    const seenModes: number[] = [];
    let stored: number = SessionMode.Unspecified;
    let override: number | undefined;
    const grpc = connect({
      transport: createRouterTransport((router) => {
        router.service(HarnessService, {
          createSession: (request) => {
            seenModes.push(request.mode);
            stored = request.mode;
            return { sessionId: "session" };
          },
          getCompatibilityInfo: () => ({
            apiMajor: 2,
            capabilities: {},
            features: ["server_info", "session_permission_modes"],
          }),
          getSession: (request) => ({
            session: { mode: override ?? stored, sessionId: request.sessionId },
          }),
          setMode: (request) => {
            seenModes.push(request.mode);
            stored = request.mode;
            return { session: { mode: stored, sessionId: request.sessionId } };
          },
        });
      }),
      transportKind: "grpc",
    });

    const session = await grpc.sessions.create({ mode: SessionMode.Auto });
    expect((await session.snapshot()).mode).toBe(SessionMode.Auto);
    expect((await (await grpc.sessions.get(session.id)).snapshot()).mode).toBe(SessionMode.Auto);
    expect((await session.setMode(SessionMode.Yolo)).mode).toBe(SessionMode.Yolo);
    expect((await session.snapshot()).mode).toBe(SessionMode.Yolo);
    expect((await session.setMode(SessionMode.Auto)).mode).toBe(SessionMode.Auto);
    expect(seenModes).toEqual([SessionMode.Auto, SessionMode.Yolo, SessionMode.Auto]);

    override = SessionMode.Yolo;
    await expect(session.snapshot()).resolves.toMatchObject({ mode: SessionMode.Yolo });
    override = 6;
    await expect(session.snapshot()).rejects.toBeInstanceOf(ProtocolError);
    await grpc.close();
  });

  it("auto and yolo session modes round-trip over http", async () => {
    const seenModes: unknown[] = [];
    // Mirrors the server's modeFromString and string(session.Mode) projection.
    const canonical: Record<string, string> = {
      accept_edits: "acceptEdits",
      auto: "auto",
      default: "default",
      plan: "plan",
      yolo: "yolo",
    };
    let stored = "";
    let override: string | undefined;
    const http = connect({
      transport: createHttpTransport({
        baseUrl: "http://mecatl.test",
        fetch: async (input, init) => {
          const path = new URL(String(input)).pathname;
          if (path === "/v1/compatibility") {
            return Response.json({
              api_major: 2,
              capabilities: {},
              features: ["server_info", "session_permission_modes"],
            });
          }
          const body = init?.body === undefined ? {} : JSON.parse(String(init.body));
          if (path === "/v1/sessions") {
            seenModes.push(body.mode);
            stored = canonical[body.mode] ?? "";
            return Response.json({ session_id: "session" }, { status: 201 });
          }
          if (path === "/v1/sessions/session/mode") {
            seenModes.push(body.mode);
            stored = canonical[body.mode] ?? "";
            return Response.json({ mode: stored, session_id: "session" });
          }
          if (path === "/v1/sessions/session") {
            return Response.json({ mode: override ?? stored, session_id: "session" });
          }
          throw new Error(`unexpected path ${path}`);
        },
      }),
      transportKind: "http",
    });

    const session = await http.sessions.create({ mode: SessionMode.Auto });
    expect((await session.snapshot()).mode).toBe(SessionMode.Auto);
    expect((await (await http.sessions.get(session.id)).snapshot()).mode).toBe(SessionMode.Auto);
    expect((await session.setMode(SessionMode.Yolo)).mode).toBe(SessionMode.Yolo);
    expect((await session.snapshot()).mode).toBe(SessionMode.Yolo);
    expect((await session.setMode(SessionMode.AcceptEdits)).mode).toBe(SessionMode.AcceptEdits);
    expect((await session.setMode(SessionMode.Auto)).mode).toBe(SessionMode.Auto);
    expect(seenModes).toEqual(["auto", "yolo", "accept_edits", "auto"]);

    override = "yolo";
    expect((await session.snapshot()).mode).toBe(SessionMode.Yolo);
    override = "acceptEdits";
    expect((await session.snapshot()).mode).toBe(SessionMode.AcceptEdits);
    override = "";
    expect((await session.snapshot()).mode).toBe(SessionMode.Unspecified);
    await http.close();
  });

  it("an unspecified http create omits mode so the server default applies", async () => {
    const createBodies: Record<string, unknown>[] = [];
    const http = connect({
      transport: createHttpTransport({
        baseUrl: "http://mecatl.test",
        fetch: async (input, init) => {
          const path = new URL(String(input)).pathname;
          if (path === "/v1/compatibility") {
            return Response.json({
              api_major: 2,
              capabilities: {},
              features: ["server_info", "session_permission_modes"],
            });
          }
          if (path === "/v1/sessions") {
            createBodies.push(init?.body === undefined ? {} : JSON.parse(String(init.body)));
            return Response.json({ session_id: "session" }, { status: 201 });
          }
          if (path === "/v1/sessions/session") {
            return Response.json({ mode: "yolo", session_id: "session" });
          }
          throw new Error(`unexpected path ${path}`);
        },
      }),
      transportKind: "http",
    });
    const session = await http.sessions.create({});
    await http.sessions.create({ mode: SessionMode.Default });
    expect("mode" in (createBodies[0] ?? {})).toBe(false);
    expect(createBodies[1]?.mode).toBe("default");
    expect((await session.snapshot()).mode).toBe(SessionMode.Yolo);
    await http.close();
  });

  it("agentDefinitionName and transcript point lookup round-trip over grpc and http", async () => {
    const grpcCreateRequests: string[] = [];
    const grpcTranscriptRequests: Array<{ incarnation: string; toolCallId: string }> = [];
    const grpc = connect({
      transport: createRouterTransport((router) => {
        router.service(HarnessService, {
          createSession: (request) => {
            grpcCreateRequests.push(request.agentDefinitionName);
            return {
              resolvedAgentDefinitionName: request.agentDefinitionName,
              sessionId: "agent-session",
            };
          },
          getCompatibilityInfo: () => ({
            apiMajor: 2,
            capabilities: { mcpRefresh: true },
            features: [
              ServerFeature.ServerInfo,
              ServerFeature.SessionAgentDefinitions,
              ServerFeature.TranscriptPoint,
            ],
          }),
          getSessionTranscript: (request) => {
            grpcTranscriptRequests.push({
              incarnation: request.incarnation,
              toolCallId: request.toolCallId,
            });
            return {
              complete: true,
              messages: [{ role: "assistant", text: "found" }],
              point: {
                messageIndex: 0,
                status: TranscriptPointStatus.Transcript,
                toolCallId: request.toolCallId,
              },
              sessionId: request.sessionId,
            };
          },
        });
      }),
      transportKind: "grpc",
    });

    const grpcCompatibility = await grpc.server.compatibility();
    expect(grpcCompatibility.capabilities.mcpRefresh).toBe(true);
    const grpcSession = await grpc.sessions.create({ agentDefinitionName: "reviewer" });
    const grpcTranscript = await grpcSession.transcript({
      incarnation: "inc-42",
      toolCallId: "call-7",
    });
    expect(grpcCreateRequests).toEqual(["reviewer"]);
    expect(grpcTranscriptRequests).toEqual([{ incarnation: "inc-42", toolCallId: "call-7" }]);
    expect(grpcTranscript.point).toEqual({
      archivedMessages: [],
      messageIndex: 0,
      status: TranscriptPointStatus.Transcript,
      toolCallId: "call-7",
    });
    await grpc.close();

    const httpCreateBodies: Record<string, unknown>[] = [];
    const httpTranscriptQueries: Array<{ incarnation: string | null; toolCallId: string | null }> =
      [];
    const http = connect({
      transport: createHttpTransport({
        baseUrl: "http://mecatl.test",
        fetch: async (input, init) => {
          const url = new URL(String(input));
          if (url.pathname === "/v1/compatibility") {
            return Response.json({
              api_major: 2,
              capabilities: { mcp_refresh: true },
              features: [
                ServerFeature.ServerInfo,
                ServerFeature.SessionAgentDefinitions,
                ServerFeature.TranscriptPoint,
              ],
            });
          }
          if (url.pathname === "/v1/sessions") {
            const body = init?.body === undefined ? {} : JSON.parse(String(init.body));
            httpCreateBodies.push(body);
            return Response.json(
              {
                resolved_agent_definition_name: body.agent_definition_name,
                session_id: "agent-session",
              },
              { status: 201 },
            );
          }
          if (url.pathname === "/v1/sessions/agent-session/transcript") {
            httpTranscriptQueries.push({
              incarnation: url.searchParams.get("incarnation"),
              toolCallId: url.searchParams.get("tool_call_id"),
            });
            return Response.json({
              complete: true,
              messages: [{ role: "assistant", text: "found" }],
              point: {
                message_index: 0,
                status: TranscriptPointStatus.Transcript,
                tool_call_id: url.searchParams.get("tool_call_id"),
              },
              session_id: "agent-session",
            });
          }
          throw new Error(`unexpected path ${url.pathname}`);
        },
      }),
      transportKind: "http",
    });

    const httpCompatibility = await http.server.compatibility();
    expect(httpCompatibility.capabilities.mcpRefresh).toBe(true);
    const httpSession = await http.sessions.create({ agentDefinitionName: "reviewer" });
    const httpTranscript = await httpSession.transcript({
      incarnation: "inc-42",
      toolCallId: "call-7",
    });
    expect(httpCreateBodies).toEqual([{ agent_definition_name: "reviewer" }]);
    expect(httpTranscriptQueries).toEqual([{ incarnation: "inc-42", toolCallId: "call-7" }]);
    expect(httpTranscript.point).toEqual({
      archivedMessages: [],
      messageIndex: 0,
      status: TranscriptPointStatus.Transcript,
      toolCallId: "call-7",
    });
    await http.close();
  });

  it("both injected transports normalize every unary lifecycle failure class", async () => {
    const classes = ["projection", "snapshot-mutation", "acknowledgement", "acquisition"] as const;
    for (const failureClass of classes) {
      const grpcTransport = createRouterTransport((router) => {
        router.service(HarnessService, {
          compactSession: () => {
            if (failureClass === "acknowledgement") {
              throw new ConnectError("rejected", Code.InvalidArgument);
            }
            return { compacted: true };
          },
          createSession: () => {
            if (failureClass === "acquisition") {
              throw new ConnectError("rejected", Code.InvalidArgument);
            }
            return { sessionId: "session" };
          },
          getCompatibilityInfo: () => ({
            apiMajor: 2,
            capabilities: {},
            features: ["server_info"],
          }),
          getSession: () => {
            if (failureClass === "projection") {
              throw new ConnectError("rejected", Code.InvalidArgument);
            }
            return { session: { mode: SessionMode.Default, sessionId: "session" } };
          },
          renameSession: () => {
            if (failureClass === "snapshot-mutation") {
              throw new ConnectError("rejected", Code.InvalidArgument);
            }
            return { session: { mode: SessionMode.Default, sessionId: "session" } };
          },
        });
      });
      const grpc = connect({ transport: grpcTransport, transportKind: "grpc" });
      const grpcFailure = async () => {
        if (failureClass === "acquisition") return grpc.sessions.create({});
        const session = await grpc.sessions.create({});
        if (failureClass === "projection") return session.snapshot();
        if (failureClass === "snapshot-mutation") return session.rename("title");
        return session.compact();
      };
      await expect(grpcFailure()).rejects.toBeInstanceOf(ServerError);
      await grpc.close();

      const problem = () =>
        Response.json(
          {
            code: "invalid_argument",
            detail: "rejected",
            status: 400,
            title: "Invalid argument",
          },
          { headers: { "content-type": "application/problem+json" }, status: 400 },
        );
      const httpTransport = createHttpTransport({
        baseUrl: "http://mecatl.test",
        fetch: async (input) => {
          const path = new URL(String(input)).pathname;
          if (path === "/v1/compatibility")
            return Response.json({ api_major: 2, capabilities: {}, features: ["server_info"] });
          if (path === "/v1/sessions") {
            return failureClass === "acquisition"
              ? problem()
              : Response.json({ session_id: "session" });
          }
          if (path === "/v1/sessions/session") {
            return failureClass === "projection"
              ? problem()
              : Response.json({ mode: "default", session_id: "session" });
          }
          if (path.endsWith("/rename")) {
            return failureClass === "snapshot-mutation"
              ? problem()
              : Response.json({ mode: "default", session_id: "session" });
          }
          if (path.endsWith("/compact")) {
            return failureClass === "acknowledgement"
              ? problem()
              : Response.json({ compacted: true });
          }
          throw new Error(`unexpected path ${path}`);
        },
      });
      const http = connect({ transport: httpTransport, transportKind: "http" });
      const httpFailure = async () => {
        if (failureClass === "acquisition") return http.sessions.create({});
        const session = await http.sessions.create({});
        if (failureClass === "projection") return session.snapshot();
        if (failureClass === "snapshot-mutation") return session.rename("title");
        return session.compact();
      };
      await expect(httpFailure()).rejects.toBeInstanceOf(ServerError);
      await http.close();
    }
  });
});
