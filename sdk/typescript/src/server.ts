import type {
  DescMessage,
  DescMethodUnary,
  MessageInitShape,
  MessageShape,
} from "@bufbuild/protobuf";

import { ProtocolError, type TransportKind, UnsupportedFeatureError } from "./errors.js";
import {
  type GetCompatibilityInfoResponse,
  type GetServerInfoResponse,
  HarnessService,
} from "./gen/mecatl/v1/harness_pb.js";
import type { RequestOptions } from "./namespaces-core.js";
import { SUPPORTED_API_MAJOR } from "./raw.js";
import { projectServerCapabilities, type ServerCapabilities } from "./session-projections.js";

// BEGIN MECATL_SERVER_FEATURES
/** Known server feature identifiers. Unknown identifiers remain observable. @public */
export const ServerFeature = {
  ExactPlanAskControl: "exact_plan_ask_control",
  ExecutionTemplates: "execution_templates",
  HttpSteer: "http_steer",
  McpServersOnCreate: "mcp_servers_on_create",
  ModelEffortLevels: "model_effort_levels",
  PromptFreeControls: "prompt_free_controls",
  RefusedModeRecovery: "refused_mode_recovery",
  ScheduleSetup: "schedule_setup",
  ScheduleSetupCeiling: "schedule_setup_ceiling",
  ScheduleUpdatePrecondition: "schedule_update_precondition",
  ServerInfo: "server_info",
  SessionActivityInventory: "session_activity_inventory",
  SessionAgentDefinitions: "session_agent_definitions",
  SessionModelReset: "session_model_reset",
  SessionModelSwitch: "session_model_switch",
  SessionPermissionModes: "session_permission_modes",
  SkillFiles: "skill_files",
  TranscriptPoint: "transcript_point",
  WatchSessionEvents: "watch_session_events",
} as const;
// END MECATL_SERVER_FEATURES

/** One known server feature identifier. @public */
export type ServerFeature = (typeof ServerFeature)[keyof typeof ServerFeature];

// BEGIN MECATL_SERVER_POSTURES
/** Known server posture values. Unknown capability values remain observable. @public */
export const ServerPosture = {
  Strict: "strict",
  Trusted: "trusted",
  Auto: "auto",
  Yolo: "yolo",
} as const;
// END MECATL_SERVER_POSTURES

/** One known server posture value. @public */
export type ServerPosture = (typeof ServerPosture)[keyof typeof ServerPosture];

/** A detached view of one server compatibility negotiation. @public */
export interface ServerCompatibility {
  /** The wire-contract major supported by this SDK. */
  readonly apiMajor: typeof SUPPORTED_API_MAJOR;
  /** Deployment capabilities currently enabled by the operator. */
  readonly capabilities: ServerCapabilities;
  /** Open build-feature identifiers advertised on this listener. */
  readonly features: ReadonlySet<string>;
  /** Optional operator-authored deployment label. */
  readonly deployment?: string;
}

/** Safe, display-only identity information for the connected server. @public */
export interface ServerInfo {
  /** Linker-stamped server build identity. */
  readonly buildId: string;
  /** Stable server composition family, or `unknown`. */
  readonly serverImplementation: string;
  /** Sanitized provider endpoint for diagnostics, never connection configuration. */
  readonly llmProviderDisplayEndpoint?: string;
}

/** Selector accepted by {@link Server.info}. @public */
export interface ServerInfoOptions {
  /** Already-known provider ID to select for the diagnostic endpoint projection. */
  readonly providerId?: string;
}

/** Operator-projected eligible revision; never a recipe or execution authority. @public */
export interface ExecutionTemplateInfo {
  readonly template: { readonly id: string; readonly revision: string };
  readonly name: string;
  readonly description: string;
  readonly displayToken: string;
  readonly extensions: Readonly<Record<string, string>>;
  /** Declared, not the effective capabilities of a bound session. */
  readonly capabilities: readonly string[];
}

/** Bounded authenticated template inventory. @public */
export interface ExecutionTemplateInventory {
  readonly items: readonly ExecutionTemplateInfo[];
  readonly inventoryRevision: string;
}

/** Pre-session compatibility and safe server-identity operations. @public */
export interface Server {
  /** List eligible templates for the authenticated caller; requires enabled capability. */
  executionTemplates(options?: RequestOptions): Promise<ExecutionTemplateInventory>;
  /**
   * Starts a fresh compatibility negotiation and makes it the generation shared
   * by subsequent ordinary operations.
   *
   * @param options - Request headers, cancellation signal, and deadline.
   * @returns A detached compatibility projection.
   */
  compatibility(options?: RequestOptions): Promise<ServerCompatibility>;
  /**
   * Reads safe server identity after an ordinary cached compatibility preflight.
   *
   * @param options - Optional exact provider selector.
   * @param requestOptions - Request headers, cancellation signal, and deadline.
   * @returns Detached display-only server identity.
   */
  info(options?: ServerInfoOptions, requestOptions?: RequestOptions): Promise<ServerInfo>;
}

interface ServerOperations {
  compatibility(
    options: RequestOptions | undefined,
    refresh: boolean,
  ): Promise<ServerCompatibility>;
  readonly transportKind: TransportKind;
  unary<I extends DescMessage, O extends DescMessage>(
    method: DescMethodUnary<I, O>,
    input: MessageInitShape<I>,
    options?: RequestOptions,
  ): Promise<MessageShape<O>>;
}

/** Reports whether a JavaScript string contains only well-formed Unicode scalar values. */
export function isWellFormedUnicode(value: string): boolean {
  for (let index = 0; index < value.length; index += 1) {
    const unit = value.charCodeAt(index);
    if (unit < 0xd800 || unit > 0xdfff) continue;
    if (unit > 0xdbff) return false;
    if (index + 1 >= value.length) return false;
    const next = value.charCodeAt(index + 1);
    if (next < 0xdc00 || next > 0xdfff) return false;
    index += 1;
  }
  return true;
}

function utf8Bytes(value: string): number {
  return new TextEncoder().encode(value).byteLength;
}

function printableSingleLine(value: string): boolean {
  return /^(?:[\p{L}\p{M}\p{N}\p{P}\p{S}]| )+$/u.test(value);
}

function protocol(message: string, transport: TransportKind): ProtocolError {
  return new ProtocolError(message, { transport });
}

const MAX_DEPLOYMENT_ID_BYTES = 128;

function deployment(value: string, transport: TransportKind): string | undefined {
  if (value === "") return undefined;
  if (
    !isWellFormedUnicode(value) ||
    utf8Bytes(value) > MAX_DEPLOYMENT_ID_BYTES ||
    value.trim() === "" ||
    !printableSingleLine(value)
  ) {
    throw protocol("GetCompatibilityInfo returned an invalid deployment label", transport);
  }
  return value;
}

/** Validates and detaches a successful compatibility response. */
export function projectServerCompatibility(
  value: GetCompatibilityInfoResponse,
  transport: TransportKind,
): ServerCompatibility {
  if (value.capabilities === undefined) {
    throw protocol("GetCompatibilityInfo returned no capabilities", transport);
  }
  if (value.features.length === 0) {
    throw protocol("GetCompatibilityInfo returned no feature identifiers", transport);
  }
  const features = new Set<string>();
  for (const feature of value.features) {
    if (feature === "") {
      throw protocol("GetCompatibilityInfo returned an empty feature identifier", transport);
    }
    if (features.has(feature)) {
      throw protocol("GetCompatibilityInfo returned a duplicate feature identifier", transport);
    }
    features.add(feature);
  }
  const deploymentValue = deployment(value.deployment, transport);
  return {
    apiMajor: SUPPORTED_API_MAJOR,
    capabilities: projectServerCapabilities(value.capabilities),
    features,
    ...(deploymentValue === undefined ? {} : { deployment: deploymentValue }),
  };
}

/** Returns a caller-owned copy without imposing runtime freeze semantics. */
export function cloneServerCompatibility(value: ServerCompatibility): ServerCompatibility {
  return structuredClone(value);
}

function cleanEscapedPath(value: string): string {
  const output: string[] = [];
  for (const segment of value.split("/")) {
    if (segment === "" || segment === ".") continue;
    if (segment === "..") output.pop();
    else output.push(segment);
  }
  return `/${output.join("/")}`;
}

function canonicalDiagnosticEndpoint(value: string): boolean {
  if (
    value === "" ||
    !isWellFormedUnicode(value) ||
    utf8Bytes(value) > 2_048 ||
    /[\p{Cc}\p{Cf}]/u.test(value)
  ) {
    return false;
  }
  const match = /^([a-z][a-z0-9+.-]*):\/\/([^\\/?#@]+)(\/[^?#]*)?$/u.exec(value);
  if (match === null) return false;
  const [, scheme, authority, path = ""] = match;
  if (
    scheme === undefined ||
    authority === undefined ||
    authority === "" ||
    authority.includes("%")
  ) {
    return false;
  }
  if (path === "" || !/^\/(?:[A-Za-z0-9._~!$&'()*+,;=:@%-]|\/)*$/u.test(path)) return false;
  if (/%(?![0-9A-Fa-f]{2})/u.test(path)) return false;
  if (cleanEscapedPath(path) !== path) return false;
  try {
    const parsed = new URL(value);
    return (
      parsed.protocol === `${scheme}:` &&
      parsed.username === "" &&
      parsed.password === "" &&
      parsed.search === "" &&
      parsed.hash === ""
    );
  } catch {
    return false;
  }
}

function compatibilityPreflightOptions(
  options: RequestOptions | undefined,
): RequestOptions | undefined {
  if (options === undefined) return undefined;
  const copy = { ...options };
  Reflect.deleteProperty(copy, "onHeader");
  Reflect.deleteProperty(copy, "onTrailer");
  return copy;
}

function serverImplementation(value: string, transport: TransportKind): string {
  const trimmed = value.trim();
  if (trimmed === "") return "unknown";
  if (!/^[a-z][a-z0-9-]{0,63}$/u.test(trimmed)) {
    throw protocol("GetServerInfo returned an invalid server implementation", transport);
  }
  return trimmed;
}

/** Validates and detaches a successful server-info response. */
export function projectServerInfo(
  value: GetServerInfoResponse,
  transport: TransportKind,
): ServerInfo {
  const buildId = value.buildId.trim();
  if (buildId === "") {
    throw protocol("GetServerInfo returned an invalid build identity", transport);
  }
  const implementation = serverImplementation(value.serverImplementation, transport);
  const endpoint = value.llmProviderDisplayEndpoint;
  if (endpoint !== "" && !canonicalDiagnosticEndpoint(endpoint)) {
    throw protocol("GetServerInfo returned an invalid provider display endpoint", transport);
  }
  return {
    buildId,
    serverImplementation: implementation,
    ...(endpoint === "" ? {} : { llmProviderDisplayEndpoint: endpoint }),
  };
}

/** Internal constructor used by the transport-neutral client. */
export function createServer(operations: ServerOperations): Server {
  return {
    executionTemplates: async (options) => {
      const compatibility = await operations.compatibility(options, false);
      if (
        !compatibility.features.has(ServerFeature.ExecutionTemplates) ||
        !compatibility.capabilities.executionTemplates
      ) {
        throw new UnsupportedFeatureError(ServerFeature.ExecutionTemplates, {
          transport: operations.transportKind,
        });
      }
      const result = await operations.unary(
        HarnessService.method.listExecutionTemplates,
        {},
        options,
      );
      if (result.items.length > 64)
        throw protocol("ListExecutionTemplates exceeded inventory bound", operations.transportKind);
      return {
        inventoryRevision: result.inventoryRevision,
        items: result.items.map((item) => ({
          template: { id: item.template?.id ?? "", revision: item.template?.revision ?? "" },
          name: item.name,
          description: item.description,
          displayToken: item.displayToken,
          extensions: { ...item.extensions },
          capabilities: [...item.capabilities],
        })),
      };
    },
    compatibility: (options) => operations.compatibility(options, true),
    info: async (options = {}, requestOptions) => {
      const compatibility = await operations.compatibility(
        compatibilityPreflightOptions(requestOptions),
        false,
      );
      if (!compatibility.features.has(ServerFeature.ServerInfo)) {
        throw new UnsupportedFeatureError(ServerFeature.ServerInfo, {
          transport: operations.transportKind,
        });
      }
      const input =
        Object.hasOwn(options, "providerId") && options.providerId !== undefined
          ? { providerId: options.providerId }
          : {};
      const response = await operations.unary(
        HarnessService.method.getServerInfo,
        input,
        requestOptions,
      );
      return projectServerInfo(response, operations.transportKind);
    },
  };
}
