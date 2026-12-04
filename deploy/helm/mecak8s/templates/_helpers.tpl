{{- define "mecak8s.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- define "mecak8s.fullname" -}}
{{- if .Values.fullnameOverride }}{{ .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}{{ else }}{{ printf "%s-%s" .Release.Name (include "mecak8s.name" .) | trunc 63 | trimSuffix "-" }}{{ end }}
{{- end }}
{{- define "mecak8s.telemetryConfigMapName" -}}
{{- printf "%s-telemetry" (include "mecak8s.fullname" . | trunc 53 | trimSuffix "-") | trunc 63 | trimSuffix "-" -}}
{{- end }}
{{- define "mecak8s.labels" -}}
app.kubernetes.io/name: {{ include "mecak8s.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/part-of: mecak8s
{{- end }}
{{- define "mecak8s.selectorLabels" -}}
app.kubernetes.io/name: {{ include "mecak8s.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/component: agent
{{- end }}
{{- define "mecak8s.validateImage" -}}
{{- $_ := required "image.repository is required" .Values.image.repository -}}
{{- if and .Values.image.digest .Values.image.tag -}}
{{- fail "set at most one of image.digest or image.tag" -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.redisPort" -}}
{{- $match := regexFind ":[0-9]+$" .Values.redis.endpoint -}}
{{- if eq $match "" -}}
{{- fail "redis.endpoint must end in a numeric port" -}}
{{- end -}}
{{- $port := trimPrefix ":" $match -}}
{{- if or (lt (int $port) 1) (gt (int $port) 65535) -}}
{{- fail "redis.endpoint port must be between 1 and 65535" -}}
{{- end -}}
{{- end -}}
{{/*
mecak8s.redisSecretMounted is non-empty when the external profile has at least one
Secret key to project. An empty redis.caKey selects system-trust TLS
(--redis-tls), which needs no mounted CA, so a CA-only-by-system-trust install
with no ACL mounts no Secret at all.
*/}}
{{- define "mecak8s.redisSecretMounted" -}}
{{- if not .Values.redis.local.enabled -}}
{{- if or .Values.redis.caKey .Values.redis.passwordKey .Values.redis.usernameKey -}}
mounted
{{- end -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.validateRedis" -}}
{{- if gt (int .Values.redis.follow.maxFollowers) (int .Values.redis.follow.poolSize) -}}
{{- fail "redis.follow.maxFollowers must not exceed redis.follow.poolSize" -}}
{{- end -}}
{{- if not .Values.redis.local.enabled -}}
{{- $_ := required "redis.endpoint is required when redis.local.enabled is false" .Values.redis.endpoint -}}
{{- $_ := include "mecak8s.redisPort" . -}}
{{- if and (include "mecak8s.redisSecretMounted" .) (not .Values.redis.credentialsSecret) -}}
{{- fail "redis.credentialsSecret is required when any of redis.caKey/passwordKey/usernameKey is set" -}}
{{- end -}}
{{- if and .Values.redis.usernameKey (not .Values.redis.passwordKey) -}}
{{- fail "redis.usernameKey requires redis.passwordKey" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{/*
With a hosted AS-1, mecak8s derives an unset OIDC issuer, client ID, and accepted
client IDs from it; the chart renders the same derived values.
*/}}
{{- define "mecak8s.oidcIssuer" -}}
{{- .Values.oidc.issuer | default .Values.identityBroker.as1.issuer -}}
{{- end -}}
{{- define "mecak8s.oidcClientID" -}}
{{- .Values.oidc.clientID | default .Values.identityBroker.as1.tuiClientID -}}
{{- end -}}
{{- define "mecak8s.oidcAcceptedClientIDs" -}}
{{- if .Values.oidc.acceptedClientIDs -}}{{ toJson .Values.oidc.acceptedClientIDs }}{{- else if .Values.identityBroker.as1.issuer -}}{{ toJson (list .Values.identityBroker.as1.tuiClientID) }}{{- else -}}[]{{- end -}}
{{- end -}}
{{- /* identityBrokerAS2 is identityBroker.as2 flattened with every field present, as JSON: a release upgraded with --reuse-values keeps the previous release's values, which may lack as2. */ -}}
{{- define "mecak8s.identityBrokerAS2" -}}
{{- $as2 := .Values.identityBroker.as2 | default dict -}}
{{- $upstream := $as2.upstream | default dict -}}
{{- $as1 := $as2.as1 | default dict -}}
{{- dict "clientID" ($upstream.clientID | default "") "clientSecret" ($upstream.clientSecret | default dict) "caSecret" ($as1.caSecret | default dict) "allowPrivateAddresses" ($as1.allowPrivateAddresses | default false) | toJson -}}
{{- end -}}
{{- /* identityBrokerKeyDir is where the identity broker's key Secrets are projected, one directory per role. */ -}}
{{- define "mecak8s.identityBrokerKeyDir" -}}/var/run/secrets/identity-broker{{- end -}}
{{- /* identityBrokerSettingFields maps each identityBroker.settings value to its configuration file field. */ -}}
{{- define "mecak8s.identityBrokerSettingFields" -}}
{{- dict "idJAGMaxLifetime" "id_jag_max_lifetime" "scheduleGrantMaxLifetime" "schedule_grant_max_lifetime" "idJAGLifetime" "id_jag_lifetime" "credentialLifetime" "credential_lifetime" "clientAssertionLifetime" "client_assertion_lifetime" "clockSkew" "clock_skew" "as1RequestTimeout" "as1_request_timeout" "as2RequestTimeout" "as2_request_timeout" | toJson -}}
{{- end -}}
{{- /* identityBrokerSigningKey is a signing key's configuration file entry: its key file under <role>/ and, only when it has fallbacks, their files under <role>-fallback-<i>/, where the key projection puts them. */ -}}
{{- define "mecak8s.identityBrokerSigningKey" -}}
{{- $entry := dict "key_file" (printf "%s/%s/%s" .dir .role .ref.key) -}}
{{- $files := list -}}
{{- range $i, $fallback := .ref.fallbacks -}}{{- $files = append $files (printf "%s/%s-fallback-%d/%s" $.dir $.role $i $fallback.key) -}}{{- end -}}
{{- with $files -}}{{- $_ := set $entry "fallback_key_files" . -}}{{- end -}}
{{- $entry | toJson -}}
{{- end -}}
{{- /* identityBrokerConfig is the identity broker's configuration file: non-secret, it names the key files the Secrets project. */ -}}
{{- define "mecak8s.identityBrokerConfig" -}}
{{- $broker := .Values.identityBroker -}}
{{- $dir := include "mecak8s.identityBrokerKeyDir" . -}}
{{- $keys := dict "agent_issuer" (include "mecak8s.identityBrokerSigningKey" (dict "dir" $dir "role" "agent-issuer" "ref" $broker.keys.agentIssuer) | fromJson) -}}
{{- with $broker.keys.brokerClient -}}{{- if .secretName -}}
{{- $_ := set $keys "broker_client" (dict "key_file" (printf "%s/broker-client/%s" $dir .key) "key_set_file" (printf "%s/broker-client-key-set/%s" $dir .keySet.key)) -}}
{{- end -}}{{- end -}}
{{- with $broker.keys.as1Signing -}}{{- if .secretName -}}
{{- $_ := set $keys "as1_signing" (include "mecak8s.identityBrokerSigningKey" (dict "dir" $dir "role" "as1-signing" "ref" .) | fromJson) -}}
{{- end -}}{{- end -}}
{{- $doc := dict "trust_domain" $broker.trustDomain "audience" $broker.audience "keys" $keys -}}
{{- /* Each setting is rendered only when set: the loader refuses unknown fields, so an older image would refuse the file. */ -}}
{{- $settings := $broker.settings | default dict -}}
{{- range $value, $field := include "mecak8s.identityBrokerSettingFields" . | fromJson -}}
{{- with get $settings $value -}}{{- $_ := set $doc $field . -}}{{- end -}}
{{- end -}}
{{- with $broker.gateways -}}
{{- $entries := list -}}
{{- range . -}}
{{- $entries = append $entries (dict "kind" .kind "as2_issuer" .as2Issuer "token_endpoint" .tokenEndpoint "resource" .resource "servers" (.servers | default list)) -}}
{{- end -}}
{{- $_ := set $doc "gateways" $entries -}}
{{- end -}}
{{- $doc | toPrettyJson -}}
{{- end -}}
{{- /* mcpSigningKeyDir is where the embedded MCP gateway's signing key and its fallbacks are projected. */ -}}
{{- define "mecak8s.mcpSigningKeyDir" -}}/var/run/secrets/mcp-broker-signing-key{{- end -}}
{{- /* mcpServerCADir is where each OAuth MCP server's trust.caSecret is projected, one directory per lowercased server name. */ -}}
{{- define "mecak8s.mcpServerCADir" -}}/var/run/secrets/mcp-server-ca{{- end -}}
{{- /* mcpServerCAs is the OAuth MCP servers with a trust.caSecret, as {dir, secretName, key} entries in a JSON list under "cas". */ -}}
{{- define "mecak8s.mcpServerCAs" -}}
{{- $cas := list -}}
{{- range $server := .Values.mcp.servers -}}
{{- if eq $server.auth.mode "oauth" -}}
{{- $ref := (($server.auth.oauth.trust | default dict).caSecret | default dict) -}}
{{- if $ref.secretName -}}{{- $cas = append $cas (dict "dir" (lower $server.name) "secretName" $ref.secretName "key" $ref.key) -}}{{- end -}}
{{- end -}}
{{- end -}}
{{- dict "cas" $cas | toJson -}}
{{- end -}}
{{- /* issuerKey normalizes an issuer URL as mecak8s compares issuers: scheme and host lowercased, a default port dropped, the path compared as written without a trailing slash. mecak8s's startup check is authoritative; this only avoids rendering a release that crash-loops. */ -}}
{{- define "mecak8s.issuerKey" -}}
{{- $u := urlParse . -}}
{{- $scheme := lower $u.scheme -}}
{{- $host := lower $u.host -}}
{{- if or (and (eq $scheme "https") (hasSuffix ":443" $host)) (and (eq $scheme "http") (hasSuffix ":80" $host)) -}}{{- $host = regexReplaceAll ":[0-9]+$" $host "" -}}{{- end -}}
{{- printf "%s://%s%s" $scheme $host (trimSuffix "/" $u.path) -}}
{{- end -}}
{{- define "mecak8s.validateGatewayEntries" -}}
{{- /* mecak8s refuses these combinations at startup; fail at render time instead of crash-looping. */ -}}
{{- $broker := .Values.identityBroker -}}
{{- $gateways := $broker.gateways | default list -}}
{{- $signingKey := .Values.mcp.broker.signingKey | default dict -}}
{{- $fallbacks := $signingKey.fallbacks | default list -}}
{{- if or $signingKey.secretName $signingKey.key -}}
{{- $_ := required "mcp.broker.signingKey.secretName is required when mcp.broker.signingKey.key is set" $signingKey.secretName -}}
{{- $_ := required "mcp.broker.signingKey.key is required when mcp.broker.signingKey.secretName is set" $signingKey.key -}}
{{- end -}}
{{- if and $fallbacks (not $signingKey.secretName) -}}{{ fail "mcp.broker.signingKey.fallbacks requires mcp.broker.signingKey" }}{{- end -}}
{{- /* Shortcut: the embedded gateway's signing key is allowed only with the identity broker on; removed by #2869. */ -}}
{{- if and $signingKey.secretName (not (and $broker.enabled $gateways)) -}}{{ fail "mcp.broker.signingKey requires identityBroker.enabled with an identityBroker.gateways entry" }}{{- end -}}
{{- if $gateways -}}
{{- if not $broker.enabled -}}{{ fail "identityBroker.gateways requires identityBroker.enabled=true" }}{{- end -}}
{{- /* Shortcut: one gateway entry, of kind embedded; removed by #2812. */ -}}
{{- if gt (len $gateways) 1 -}}{{ fail "identityBroker.gateways takes at most one entry" }}{{- end -}}
{{- $entry := first $gateways -}}
{{- if eq $entry.kind "external" -}}{{ fail "identityBroker.gateways[0].kind external: external gateways are not supported yet (#2812)" }}{{- end -}}
{{- $brokerClient := ($broker.keys | default dict).brokerClient | default dict -}}
{{- $_ := required "identityBroker.gateways requires identityBroker.keys.brokerClient, which the broker authenticates to the gateway's authorization server with" $brokerClient.secretName -}}
{{- $_ := required "identityBroker.gateways requires mcp.broker.signingKey: the embedded gateway's signing key" $signingKey.secretName -}}
{{- $oauth := list -}}
{{- range .Values.mcp.servers -}}{{- if eq .auth.mode "oauth" -}}{{- $oauth = append $oauth .name -}}{{- end -}}{{- end -}}
{{- if not (and $oauth .Values.mcp.broker.callbackURL) -}}{{ fail "identityBroker.gateways declares an embedded gateway, which needs mcp.broker.callbackURL and an mcp.servers entry with auth.mode oauth" }}{{- end -}}
{{- $issuer := printf "%s/v1/mcp/broker" (regexFind "^https://[^/?#]+" .Values.mcp.broker.callbackURL) -}}
{{- range $field, $want := dict "as2Issuer" $issuer "tokenEndpoint" (printf "%s/oauth/token" $issuer) "resource" (printf "%s/mcp" $issuer) -}}
{{- if ne (get $entry $field) $want -}}{{ fail (printf "identityBroker.gateways[0].%s must be %s, which the embedded gateway derives from mcp.broker.callbackURL" $field $want) }}{{- end -}}
{{- end -}}
{{- if and $broker.as1.issuer (eq (include "mecak8s.issuerKey" $broker.as1.issuer) (include "mecak8s.issuerKey" $issuer)) -}}{{ fail "identityBroker.gateways[0].as2Issuer must differ from identityBroker.as1.issuer: the broker client authenticates to both with one key" }}{{- end -}}
{{- range $entry.servers -}}
{{- if not (has . $oauth) -}}{{ fail (printf "identityBroker.gateways[0].servers entry %q is not an mcp.servers name with auth.mode oauth" .) }}{{- end -}}
{{- end -}}
{{- /* Routing servers needs AS-2 to trust the hosted AS-1's ID-JAGs. */ -}}
{{- if $entry.servers -}}
{{- /* With servers routed, enrollment lists them with the identity broker's tokens and asks for no OAuth sign-in, so it cannot enroll another OAuth server. */ -}}
{{- range $oauth -}}
{{- if not (has . $entry.servers) -}}{{ fail (printf "identityBroker.gateways[0].servers routes servers, so it must route every mcp.servers entry with auth.mode oauth; %q is not routed" .) }}{{- end -}}
{{- end -}}
{{- if not $broker.as1.issuer -}}{{ fail "identityBroker.gateways[0].servers requires identityBroker.as1.issuer: the broker obtains ID-JAGs for the gateway from the AS-1 it hosts" }}{{- end -}}
{{- if not (include "mecak8s.identityBrokerAS2" $ | fromJson).clientID -}}{{ fail "identityBroker.gateways[0].servers requires identityBroker.as2.upstream.clientID: the embedded gateway's authorization server (AS-2) trusts AS-1's ID-JAGs only once it is registered at the identity provider AS-1 signs users in at" }}{{- end -}}
{{- end -}}
{{- end -}}
{{- /* The same Secret key is the same key; mecak8s also compares the keys themselves. */ -}}
{{- if $signingKey.secretName -}}
{{- $keys := $broker.keys | default dict -}}
{{- $agentIssuer := $keys.agentIssuer | default dict -}}
{{- $as1Signing := $keys.as1Signing | default dict -}}
{{- range $name, $refs := dict "identityBroker.keys.agentIssuer" (prepend ($agentIssuer.fallbacks | default list) $agentIssuer) "identityBroker.keys.brokerClient" (list ($keys.brokerClient | default dict)) "identityBroker.keys.as1Signing" (prepend ($as1Signing.fallbacks | default list) $as1Signing) -}}
{{- range $ref := $refs -}}
{{- range $own := prepend $fallbacks $signingKey -}}
{{- if and $ref.secretName (eq $ref.secretName $own.secretName) (eq $ref.key $own.key) -}}{{ fail (printf "mcp.broker.signingKey and %s name the same Secret key %s/%s; each role needs its own key" $name $ref.secretName $ref.key) }}{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.validateIdentityBroker" -}}
{{- /* mecak8s refuses these combinations at startup; fail at render time instead of crash-looping. */ -}}
{{- $broker := .Values.identityBroker -}}
{{- $as1 := $broker.as1 -}}
{{- /* An upgrade with --reuse-values keeps the previous release's values, which may lack trustDomain, audience, and keys; the schema requires them only with the broker enabled. */ -}}
{{- $keys := $broker.keys | default dict -}}
{{- $agentIssuer := $keys.agentIssuer | default dict -}}
{{- $brokerClient := $keys.brokerClient | default dict -}}
{{- $keySet := $brokerClient.keySet | default dict -}}
{{- $as1Signing := $keys.as1Signing | default dict -}}
{{- /* Checked first, so an upgrade with the old value learns where it went. */ -}}
{{- with $as1.signingKey -}}{{- if or .secretName .key -}}{{ fail "identityBroker.as1.signingKey moved to identityBroker.keys.as1Signing: set the key there, and clear identityBroker.as1.signingKey.secretName and identityBroker.as1.signingKey.key" }}{{- end -}}{{- end -}}
{{- range $arg := .Values.extraArgs -}}
{{- /* Only identityBroker.enabled also renders the one replica and Recreate strategy the process-local broker state needs. */ -}}
{{- if regexMatch "^--?enable-identity-broker(=|$)" (toString $arg) -}}
{{- fail (printf "extraArgs entry %q enables the identity broker without the single replica it needs; remove it and set identityBroker.enabled=true" (toString $arg)) -}}
{{- end -}}
{{- end -}}
{{- if $broker.enabled -}}
{{- if and .Values.oidc.enabled (ne .Values.oidc.ownerIdentity "sub_id") -}}{{ fail "identityBroker.enabled with oidc.enabled requires oidc.ownerIdentity=sub_id" }}{{- end -}}
{{- /* Go's flag parser takes one or two leading dashes, a bool value only after "=", and a string value after "=" or in the next argument; the last setting wins. */ -}}
{{- $noShell := false -}}
{{- $emptyShell := false -}}
{{- $shellValueNext := false -}}
{{- range $arg := .Values.extraArgs -}}
{{- $a := toString $arg -}}
{{- if $shellValueNext -}}
{{- $emptyShell = eq $a "" -}}
{{- $shellValueNext = false -}}
{{- else if regexMatch "^--?(identity-broker-as[12]-[a-z0-9-]+|identity-broker-subject-claim|identity-broker-config)(=|$)" $a -}}
{{- fail (printf "extraArgs entry %q sets an identity broker flag, which the chart owns when identityBroker.enabled is true; remove it and set identityBroker values instead" $a) -}}
{{- else if regexMatch "^--?workspace(=|$)" $a -}}
{{- fail (printf "extraArgs entry %q sets a workspace, which identityBroker.enabled refuses: the identity broker cannot run with a workspace on the mecak8s process's filesystem, as its keys are files there, which sessions' file tools could read; remove it for file-less sessions, or use redis.filesystem.enabled or execution.enabled instead" $a) -}}
{{- else if regexMatch "^--?no-shell(=|$)" $a -}}
{{- $noShell = regexMatch "^--?no-shell(=(1|t|T|TRUE|true|True))?$" $a -}}
{{- else if regexMatch "^--?shell$" $a -}}
{{- $shellValueNext = true -}}
{{- else if regexMatch "^--?shell=" $a -}}
{{- $emptyShell = regexMatch "^--?shell=$" $a -}}
{{- end -}}
{{- end -}}
{{- if not (or $noShell $emptyShell .Values.redis.filesystem.enabled) -}}{{ fail "identityBroker.enabled requires no shell in the mecak8s process: add --no-shell to extraArgs, or --shell= with execution.enabled to keep the remote Shell" }}{{- end -}}
{{- /* Shortcut: the identity broker's keys are files in this process's filesystem, so it refuses a local workspace; removed by #2807 (the broker runs as its own service). */ -}}
{{- if .Values.workspace -}}{{ fail "identityBroker.enabled cannot be used with workspace: the identity broker cannot run with a workspace on the mecak8s process's filesystem, as its keys are files there, which sessions' file tools could read; leave workspace empty for file-less sessions, or use redis.filesystem.enabled or execution.enabled instead" }}{{- end -}}
{{- $_ := required "identityBroker.trustDomain is required when identityBroker.enabled is true: the agent trust domain, such as agents.example.com, which every ID-JAG names as act.iss" $broker.trustDomain -}}
{{- $_ := required "identityBroker.audience is required when identityBroker.enabled is true: the broker audience every agent credential names" $broker.audience -}}
{{- $_ := required "identityBroker.keys.agentIssuer is required when identityBroker.enabled is true: the Secret key holding the agent issuer's PEM EC P-256 private key" $agentIssuer.secretName -}}
{{- if ne (empty $brokerClient.secretName) (empty $keySet.secretName) -}}{{ fail "identityBroker.keys.brokerClient and identityBroker.keys.brokerClient.keySet are required together" }}{{- end -}}
{{- end -}}
{{- if and $broker.subjectClaim (not $as1.issuer) -}}{{ fail "identityBroker.subjectClaim requires identityBroker.as1.issuer" }}{{- end -}}
{{- $as1Set := or $as1.tuiClientID $as1.upstream.issuer $as1.upstream.clientID $as1.upstream.clientSecret.secretName $as1.upstream.clientSecret.key $as1.upstream.caSecret.secretName $as1.upstream.caSecret.key $as1.upstream.allowPrivateAddresses -}}
{{- if and $as1Set (not $as1.issuer) -}}{{ fail "identityBroker.as1 values require identityBroker.as1.issuer" }}{{- end -}}
{{- $as2 := include "mecak8s.identityBrokerAS2" . | fromJson -}}
{{- if or $as2.clientID $as2.clientSecret.secretName $as2.clientSecret.key $as2.caSecret.secretName $as2.caSecret.key $as2.allowPrivateAddresses -}}
{{- if not $as1.issuer -}}{{ fail "identityBroker.as2 values require identityBroker.as1.issuer: AS-2 trusts only the AS-1 mecak8s hosts" }}{{- end -}}
{{- if and $as2.allowPrivateAddresses (not $as2.caSecret.secretName) -}}{{ fail "identityBroker.as2.as1.allowPrivateAddresses requires identityBroker.as2.as1.caSecret" }}{{- end -}}
{{- if not $as2.clientID -}}{{ fail "identityBroker.as2 values require identityBroker.as2.upstream.clientID" }}{{- end -}}
{{- if not $broker.gateways -}}{{ fail "identityBroker.as2 values require an identityBroker.gateways entry, which sets the embedded gateway's authorization server (AS-2) up" }}{{- end -}}
{{- end -}}
{{- /* mecak8s refuses AS-1's signing key without the AS-1 that uses it. */ -}}
{{- if and $broker.enabled $as1Signing.secretName (not $as1.issuer) -}}{{ fail "identityBroker.keys.as1Signing requires identityBroker.as1.issuer: only a hosted AS-1 uses AS-1's signing key" }}{{- end -}}
{{- if $as1.issuer -}}
{{- if not $broker.enabled -}}{{ fail "identityBroker.as1.issuer requires identityBroker.enabled=true" }}{{- end -}}
{{- if not .Values.oidc.enabled -}}{{ fail "identityBroker.as1.issuer requires oidc.enabled=true" }}{{- end -}}
{{- $_ := required "identityBroker.as1.tuiClientID is required when identityBroker.as1.issuer is set" $as1.tuiClientID -}}
{{- $_ := required "identityBroker.as1.upstream.issuer is required when identityBroker.as1.issuer is set" $as1.upstream.issuer -}}
{{- $_ := required "identityBroker.as1.upstream.clientID is required when identityBroker.as1.issuer is set" $as1.upstream.clientID -}}
{{- $_ := required "identityBroker.subjectClaim is required when identityBroker.as1.issuer is set: oid for Microsoft Entra ID, or sub for an identity provider whose sub is the same across applications" $broker.subjectClaim -}}
{{- $_ := required "identityBroker.keys.brokerClient is required when identityBroker.as1.issuer is set: the Secret key holding the broker client's PEM EC P-256 private key" $brokerClient.secretName -}}
{{- $_ := required "identityBroker.keys.brokerClient.keySet is required when identityBroker.as1.issuer is set: the Secret key holding the broker client's public JWK Set" $keySet.secretName -}}
{{- $_ := required "identityBroker.keys.as1Signing is required when identityBroker.as1.issuer is set: the Secret key holding AS-1's PEM signing key" $as1Signing.secretName -}}
{{- range $name, $url := dict "identityBroker.as1.issuer" $as1.issuer "identityBroker.as1.upstream.issuer" $as1.upstream.issuer -}}
{{- if not (regexMatch "^https://[^/?#@[:space:]]+(/[^?#[:space:]]*)?$" $url) -}}{{ fail (printf "%s must be an https URL with a host and no credentials, query, or fragment" $name) }}{{- end -}}
{{- end -}}
{{- if and $as1.upstream.allowPrivateAddresses (not $as1.upstream.caSecret.secretName) -}}{{ fail "identityBroker.as1.upstream.allowPrivateAddresses requires identityBroker.as1.upstream.caSecret" }}{{- end -}}
{{- $_ := required "oidc.audience is required with identityBroker.as1.issuer: it is the Mecatl API audience AS-1 issues access tokens for" .Values.oidc.audience -}}
{{- if not (regexMatch "^https?://[^/?#[:space:]]+[^#[:space:]]*$" .Values.oidc.audience) -}}{{ fail "oidc.audience must be an absolute http or https URL with a host and no fragment when identityBroker.as1.issuer is set: AS-1 refuses any other audience" }}{{- end -}}
{{- $_ := required "oidc.resource is required with identityBroker.as1.issuer: mecatui finds AS-1 through the protected-resource metadata" .Values.oidc.resource -}}
{{- if .Values.oidc.allowPrivateHTTPSIssuer -}}{{ fail "oidc.allowPrivateHTTPSIssuer cannot be used with identityBroker.as1.issuer: mecak8s reaches the AS-1 it hosts without the network" }}{{- end -}}
{{- if .Values.oidc.jwksURI -}}{{ fail "oidc.jwksURI cannot be used with identityBroker.as1.issuer: AS-1's discovery document supplies its keys" }}{{- end -}}
{{- if and .Values.oidc.issuer (ne .Values.oidc.issuer $as1.issuer) -}}{{ fail "oidc.issuer must be empty or equal identityBroker.as1.issuer" }}{{- end -}}
{{- if and .Values.oidc.clientID (ne .Values.oidc.clientID $as1.tuiClientID) -}}{{ fail "oidc.clientID must be empty or equal identityBroker.as1.tuiClientID" }}{{- end -}}
{{- if and .Values.oidc.acceptedClientIDs (not (has $as1.tuiClientID .Values.oidc.acceptedClientIDs)) -}}{{ fail "oidc.acceptedClientIDs must include identityBroker.as1.tuiClientID" }}{{- end -}}
{{- end -}}
{{- range $name, $ref := dict "identityBroker.keys.agentIssuer" $agentIssuer "identityBroker.keys.brokerClient" (pick $brokerClient "secretName" "key") "identityBroker.keys.brokerClient.keySet" $keySet "identityBroker.keys.as1Signing" $as1Signing "identityBroker.as1.upstream.clientSecret" $as1.upstream.clientSecret "identityBroker.as1.upstream.caSecret" $as1.upstream.caSecret "identityBroker.as2.upstream.clientSecret" $as2.clientSecret "identityBroker.as2.as1.caSecret" $as2.caSecret -}}
{{- if or $ref.secretName $ref.key -}}
{{- $_ := required (printf "%s.secretName is required when %s.key is set" $name $name) $ref.secretName -}}
{{- $_ := required (printf "%s.key is required when %s.secretName is set" $name $name) $ref.key -}}
{{- end -}}
{{- end -}}
{{- range $name, $ref := dict "identityBroker.keys.agentIssuer" $agentIssuer "identityBroker.keys.as1Signing" $as1Signing -}}
{{- if and $ref.fallbacks (not $ref.secretName) -}}{{ fail (printf "%s.fallbacks requires %s" $name $name) }}{{- end -}}
{{- end -}}
{{- /* mecak8s refuses one key for two roles, fallbacks included; the same Secret key is the same key. A role may repeat its own key. */ -}}
{{- $roleOf := dict -}}
{{- $nameOf := dict -}}
{{- range $role, $refs := dict "identityBroker.keys.agentIssuer" (prepend ($agentIssuer.fallbacks | default list) $agentIssuer) "identityBroker.keys.brokerClient" (list $brokerClient) "identityBroker.keys.as1Signing" (prepend ($as1Signing.fallbacks | default list) $as1Signing) -}}
{{- range $i, $ref := $refs -}}
{{- if $ref.secretName -}}
{{- $name := $role -}}
{{- if $i -}}{{- $name = printf "%s.fallbacks[%d]" $role (sub $i 1) -}}{{- end -}}
{{- $pair := printf "%s/%s" $ref.secretName $ref.key -}}
{{- if not (hasKey $roleOf $pair) -}}
{{- $_ := set $roleOf $pair $role -}}
{{- $_ := set $nameOf $pair $name -}}
{{- else if ne (get $roleOf $pair) $role -}}
{{- fail (printf "%s and %s name the same Secret key %s; each role needs its own key" (get $nameOf $pair) $name $pair) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and (not $broker.enabled) (or $broker.trustDomain $broker.audience $agentIssuer.secretName $brokerClient.secretName $keySet.secretName $as1Signing.secretName) -}}
{{- fail "identityBroker.trustDomain, audience, and keys require identityBroker.enabled=true" -}}
{{- end -}}
{{- $settings := $broker.settings | default dict -}}
{{- range $value, $field := include "mecak8s.identityBrokerSettingFields" . | fromJson -}}
{{- if get $settings $value -}}
{{- if not $broker.enabled -}}{{ fail (printf "identityBroker.settings.%s requires identityBroker.enabled=true" $value) }}{{- end -}}
{{- /* mecak8s refuses AS-1's ID-JAG and schedule grant values without the AS-1 they configure. */ -}}
{{- if and (hasPrefix "idJAG" $value) (not $as1.issuer) -}}{{ fail (printf "identityBroker.settings.%s requires identityBroker.as1.issuer: only a hosted AS-1 issues ID-JAGs" $value) }}{{- end -}}
{{- if and (eq $value "scheduleGrantMaxLifetime") (not $as1.issuer) -}}{{ fail "identityBroker.settings.scheduleGrantMaxLifetime requires identityBroker.as1.issuer: only a hosted AS-1 issues schedule grants" }}{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.validateOIDC" -}}
{{- $issuer := include "mecak8s.oidcIssuer" . -}}
{{- $clientID := include "mecak8s.oidcClientID" . -}}
{{- $acceptedClientIDs := include "mecak8s.oidcAcceptedClientIDs" . | fromJsonArray -}}
{{- $profileSet := or .Values.oidc.resource $clientID (gt (len .Values.oidc.scopes) 0) -}}
{{- if $profileSet -}}
{{- if not .Values.oidc.enabled -}}{{ fail "oidc protected-resource profile requires oidc.enabled=true" }}{{- end -}}
{{- if not (regexMatch "^https://[^/?#[:space:]]+" $issuer) -}}{{ fail "oidc protected-resource profile requires an https:// oidc.issuer with a non-empty host" }}{{- end -}}
{{- if not .Values.oidc.resource -}}{{ fail "oidc.resource is required when protected-resource profile is set" }}{{- end -}}
{{- if not $clientID -}}{{ fail "oidc.clientID is required when protected-resource profile is set" }}{{- end -}}
{{- if or (gt (len .Values.oidc.resource) 1024) (regexMatch "[\\x00-\\x1f\\x7f-\\x9f]" .Values.oidc.resource) (regexMatch "[\\p{Cf}]" .Values.oidc.resource) (not (regexMatch "^https://[^/?#[:space:]]+(/[^?#[:space:]]*)?$" .Values.oidc.resource)) (contains "@" .Values.oidc.resource) (contains "," .Values.oidc.resource) (contains "\"" .Values.oidc.resource) (contains "\\" .Values.oidc.resource) (regexMatch "%[^0-9A-Fa-f]|%[0-9A-Fa-f][^0-9A-Fa-f]|%[0-9A-Fa-f]$" .Values.oidc.resource) (regexMatch "(^|/|%2[fF])(\\.|\\.\\.|%2[eE]|%2[eE]%2[eE]|\\.%2[eE]|%2[eE]\\.)(/|%2[fF]|$)" .Values.oidc.resource) (regexMatch "^https://:" .Values.oidc.resource) (regexMatch "^https://[^/?#:\\[]+:([^0-9/]|$)" .Values.oidc.resource) (regexMatch "^https://[^/?#:\\[]+:[0-9]+[^0-9/]" .Values.oidc.resource) (regexMatch "^https://\\[[^\\]/?#]+\\]:([^0-9/]|$)" .Values.oidc.resource) (regexMatch "^https://\\[[^\\]/?#]+\\]:[0-9]+[^0-9/]" .Values.oidc.resource) -}}{{ fail "oidc.resource must be an absolute HTTPS URL of at most 1024 bytes without credentials, query, fragment, commas, quotes, backslashes, malformed escapes, dot segments, invalid authority, control, or Unicode format characters" }}{{- end -}}
{{- $resourcePort := regexFind "^https://[^/?#:\\[]+:[0-9]+" .Values.oidc.resource -}}
{{- if $resourcePort -}}
{{- $port := regexFind ":[0-9]+" $resourcePort | trimPrefix ":" | int -}}
{{- if or (lt $port 1) (gt $port 65535) -}}{{ fail "oidc.resource port must be between 1 and 65535" }}{{- end -}}
{{- end -}}
{{- $resourceIPv6Port := regexFind "^https://\\[[^\\]/?#]+\\]:[0-9]+" .Values.oidc.resource -}}
{{- if $resourceIPv6Port -}}
{{- $port6 := regexFind "\\]:[0-9]+$" $resourceIPv6Port | trimPrefix "]:" | int -}}
{{- if or (lt $port6 1) (gt $port6 65535) -}}{{ fail "oidc.resource port must be between 1 and 65535" }}{{- end -}}
{{- end -}}
{{- if or (gt (len $clientID) 1024) (regexMatch "[\\x00-\\x1f\\x7f-\\x9f]" $clientID) (regexMatch "[\\p{Cf}]" $clientID) -}}{{ fail "oidc.clientID must be non-empty, at most 1024 bytes, and contain no control or Unicode format characters" }}{{- end -}}
{{- range $scope := .Values.oidc.scopes -}}
{{- if or (eq (trim $scope) "") (not (regexMatch "^[!-~]+$" $scope)) (contains "," $scope) (contains "\"" $scope) (contains "\\" $scope) -}}{{ fail (printf "oidc.scopes entry %q is invalid" $scope) }}{{- end -}}
{{- end -}}
{{- end -}}
{{- if not (has .Values.oidc.ownerIdentity (list "" "sub_id")) -}}{{ fail (printf "oidc.ownerIdentity %q is not supported; accepted values: sub_id" .Values.oidc.ownerIdentity) }}{{- end -}}
{{- if .Values.oidc.ownerIdentity -}}
{{- if not .Values.oidc.enabled -}}{{ fail "oidc.ownerIdentity requires oidc.enabled=true" }}{{- end -}}
{{- if not $acceptedClientIDs -}}{{ fail "oidc.ownerIdentity=sub_id requires at least one oidc.acceptedClientIDs entry" }}{{- end -}}
{{- if and $clientID (not (has $clientID $acceptedClientIDs)) -}}{{ fail (printf "oidc.clientID %q must be listed in oidc.acceptedClientIDs when oidc.ownerIdentity is sub_id" $clientID) }}{{- end -}}
{{- else if .Values.oidc.acceptedClientIDs -}}
{{- fail "oidc.acceptedClientIDs requires oidc.ownerIdentity=sub_id" -}}
{{- end -}}
{{- range $accepted := $acceptedClientIDs -}}
{{- if or (eq (trim $accepted) "") (ne (trim $accepted) $accepted) (contains "," $accepted) (regexMatch "[\\x00-\\x1f\\x7f-\\x9f]" $accepted) (regexMatch "[\\p{Cf}]" $accepted) -}}{{ fail (printf "oidc.acceptedClientIDs entry %q must be non-blank and contain no surrounding spaces, commas, control, or Unicode format characters" $accepted) }}{{- end -}}
{{- end -}}
{{- if .Values.oidc.enabled -}}
{{- $_ := required "oidc.issuer is required when oidc.enabled is true" $issuer -}}
{{- $_ := required "oidc.audience is required when oidc.enabled is true" .Values.oidc.audience -}}
{{- end -}}
{{- if .Values.oidc.allowPrivateHTTPSIssuer -}}
{{- if not .Values.oidc.enabled -}}{{ fail "oidc.allowPrivateHTTPSIssuer requires oidc.enabled" }}{{- end -}}
{{- if not (regexMatch "^https://[^/?#[:space:]]+" .Values.oidc.issuer) -}}{{ fail "oidc.allowPrivateHTTPSIssuer requires an https:// oidc.issuer with a non-empty host" }}{{- end -}}
{{- $_ := required "oidc.caSecret is required when oidc.allowPrivateHTTPSIssuer is true" .Values.oidc.caSecret -}}
{{- $_ := required "oidc.caKey is required when oidc.allowPrivateHTTPSIssuer is true" .Values.oidc.caKey -}}
{{- end -}}
{{- if or .Values.oidc.caSecret .Values.oidc.caKey -}}
{{- $_ := required "oidc.caSecret is required when oidc.caKey is set" .Values.oidc.caSecret -}}
{{- $_ := required "oidc.caKey is required when oidc.caSecret is set" .Values.oidc.caKey -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.validateExecution" -}}
{{- $execution := .Values.execution -}}
{{- if $execution.enabled -}}
{{- /* mecak8s refuses these combinations at startup; fail at render time instead of crash-looping. */ -}}
{{- if and $execution.allowedPrincipals $execution.allowedSubjects -}}{{ fail "execution.allowedPrincipals and execution.allowedSubjects are mutually exclusive" }}{{- end -}}
{{- if and $execution.allowedSubjects .Values.oidc.ownerIdentity -}}{{ fail (printf "execution.allowedSubjects matches subjects of oidc.issuer, but oidc.ownerIdentity=%s takes each owner's issuer from the token; use execution.allowedPrincipals" .Values.oidc.ownerIdentity) }}{{- end -}}
{{- end -}}
{{- range $execution.allowedPrincipals -}}
{{- /* The schema limits issuers to printable ASCII without spaces or "|"; this adds the URL form mecak8s requires. The host excludes characters Go's url.Parse refuses there, and a path "%" must start a valid escape. */ -}}
{{- if not (regexMatch "^https?://([^/?#@:\\[\\]%\\\\^`{}]+|\\[[0-9A-Fa-f:.]+\\])(:[0-9]*)?(/([^?#%]|%[0-9A-Fa-f]{2})*)?$" .issuer) -}}{{ fail (printf "execution.allowedPrincipals issuer %q must be an https:// or http:// URL with a host and no credentials, query, or fragment" .issuer) }}{{- end -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.validateTLS" -}}
{{- if .Values.tls.enabled -}}
{{- $_ := required "tls.secretName is required when tls.enabled is true" .Values.tls.secretName -}}
{{- $_ := required "tls.certKey is required when tls.enabled is true" .Values.tls.certKey -}}
{{- $_ := required "tls.keyKey is required when tls.enabled is true" .Values.tls.keyKey -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.validateLearningStore" -}}
{{- $store := .Values.learning.store -}}
{{- $tls := $store.tls -}}
{{- if or $store.tokenSecret $store.tokenKey -}}
{{- $_ := required "learning.store.tokenSecret is required when learning.store.tokenKey is set" $store.tokenSecret -}}
{{- $_ := required "learning.store.tokenKey is required when learning.store.tokenSecret is set" $store.tokenKey -}}
{{- end -}}
{{- $hasCA := or $tls.caSecret $tls.caKey -}}
{{- $hasMTLS := or $tls.mtlsSecret $tls.certKey $tls.keyKey -}}
{{- if or $hasCA $hasMTLS -}}
{{- if not $tls.enabled -}}{{ fail "learning.store TLS material requires learning.store.tls.enabled=true" }}{{- end -}}
{{- end -}}
{{- if $hasCA -}}
{{- $_ := required "learning.store.tls.caSecret is required when learning.store.tls.caKey is set" $tls.caSecret -}}
{{- $_ := required "learning.store.tls.caKey is required when learning.store.tls.caSecret is set" $tls.caKey -}}
{{- end -}}
{{- if $hasMTLS -}}
{{- $_ := required "learning.store.tls.mtlsSecret is required when mTLS material is set" $tls.mtlsSecret -}}
{{- $_ := required "learning.store.tls.certKey is required when mTLS material is set" $tls.certKey -}}
{{- $_ := required "learning.store.tls.keyKey is required when mTLS material is set" $tls.keyKey -}}
{{- end -}}
{{- if and $store.endpoint $store.tokenSecret $store.tokenKey (not $tls.enabled) (not (regexMatch "^(localhost|127(\\.[0-9]{1,3}){3}|\\[::1\\]):[0-9]+$" (lower $store.endpoint))) -}}
{{- fail "learning.store bearer token requires learning.store.tls.enabled=true for a non-loopback endpoint" -}}
{{- end -}}
{{- if and .Values.oidc.enabled $store.endpoint -}}
{{- fail "oidc.enabled cannot be combined with learning.store: ownership-enforced remote learning is unsupported" -}}
{{- end -}}
{{- range $env := .Values.extraEnv -}}
{{- if and (hasKey $env "name") (eq $env.name "MECATL_INSTALLATION_ID") -}}{{ fail "extraEnv name \"MECATL_INSTALLATION_ID\" collides with the installation identity environment variable owned by the chart" }}{{- end -}}
{{- if and (hasKey $env "name") (eq $env.name "MECATL_DRIVER_AUTH_TOKEN") -}}{{ fail "extraEnv name \"MECATL_DRIVER_AUTH_TOKEN\" collides with the learning store token environment variable owned by the chart" }}{{- end -}}
{{- end -}}
{{- end -}}
{{- define "mecak8s.validateProviderSecurity" -}}
{{- if and .Values.mockProvider .Values.security.tlsTerminatedUpstream -}}
{{- fail "security.tlsTerminatedUpstream applies only to a real provider; it is ignored when mockProvider=true, so setting both is a mistake" -}}
{{- end -}}
{{- if and (not .Values.mockProvider) (not .Values.security.allowUnsafeRealProvider) -}}
{{- if not .Values.oidc.enabled -}}
{{- fail "mockProvider=false requires oidc.enabled=true (OIDC authenticates callers); set security.allowUnsafeRealProvider=true only for local or trusted-mesh deployments" -}}
{{- end -}}
{{- if and (not .Values.tls.enabled) (not .Values.security.tlsTerminatedUpstream) -}}
{{- fail "mockProvider=false requires tls.enabled=true (TLS protects transport); set security.allowUnsafeRealProvider=true only for local or trusted-mesh deployments" -}}
{{- end -}}
{{- if and (not .Values.tls.enabled) .Values.security.tlsTerminatedUpstream (ne .Values.service.type "ClusterIP") -}}
{{- fail "security.tlsTerminatedUpstream=true with tls.enabled=false requires service.type=ClusterIP" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Validate the permission mode and guardrails checker choice. */}}
{{- define "mecak8s.validatePermissionMode" -}}
{{- $modes := list "plan" "default" "accept-edits" "auto" "yolo" -}}
{{- if not (has .Values.permissionMode $modes) -}}
{{- fail (printf "permissionMode %q is invalid: valid values are %s" (toString .Values.permissionMode) (join ", " $modes)) -}}
{{- end -}}
{{- range $arg := .Values.extraArgs -}}
{{- $a := toString $arg -}}
{{- /* Go's flag parser accepts one or two leading dashes, with the value after "=" or in the next argument. */ -}}
{{- if regexMatch "^--?(posture|permission-mode|yolo)(=|$)" $a -}}
{{- fail (printf "extraArgs entry %q sets the permission mode, which the chart owns; remove it and set permissionMode instead (--posture=strict becomes permissionMode: default, --posture=auto becomes permissionMode: auto, --posture=yolo or --yolo becomes permissionMode: yolo)" $a) -}}
{{- end -}}
{{- if regexMatch "^--?(guardrails|guardrails-model)(=|$)" $a -}}
{{- fail (printf "extraArgs entry %q sets the guardrails checker, which the chart owns; remove it and set guardrails.model, guardrails.fromSettings, or guardrails.disabled instead" $a) -}}
{{- end -}}
{{- end -}}
{{- $choices := 0 -}}
{{- if .Values.guardrails.model -}}{{- $choices = add1 $choices -}}{{- end -}}
{{- if .Values.guardrails.fromSettings -}}{{- $choices = add1 $choices -}}{{- end -}}
{{- if .Values.guardrails.disabled -}}{{- $choices = add1 $choices -}}{{- end -}}
{{- if gt $choices 1 -}}
{{- fail "set at most one of guardrails.model, guardrails.fromSettings, or guardrails.disabled" -}}
{{- end -}}
{{- if eq .Values.permissionMode "auto" -}}
{{- if .Values.guardrails.disabled -}}
{{- fail "permissionMode auto requires a guardrails checker; guardrails.disabled=true is the kill-switch: set permissionMode: yolo or remove guardrails.disabled" -}}
{{- end -}}
{{- if not (or .Values.guardrails.model .Values.guardrails.fromSettings) -}}
{{- fail "permissionMode auto requires an enforcing guardrails checker and mecak8s refuses to start without one: set guardrails.model, set guardrails.fromSettings=true when mounted settings bind the checker, or set permissionMode: yolo to run without a checker" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* Validate cross-entry MCP invariants that JSON Schema cannot express. */}}
{{- define "mecak8s.validateMCP" -}}
{{- $seen := dict -}}
{{- $ownedEnv := dict -}}
{{- $oauthCount := 0 -}}
{{- $staticCount := 0 -}}
{{- range $server := .Values.mcp.servers -}}
{{- $folded := lower $server.name -}}
{{- if hasKey $seen $folded -}}{{ fail (printf "mcp.servers name %q is duplicated case-insensitively" $server.name) }}{{- end -}}
{{- $_ := set $seen $folded true -}}
{{- $envBase := upper $server.name -}}
{{- if eq $server.auth.mode "staticBearer" -}}{{- $_ := set $ownedEnv (printf "MCP_%s_TOKEN" $envBase) true -}}{{- $staticCount = add1 $staticCount -}}{{- end -}}
{{- if eq $server.auth.mode "oauth" -}}
{{- $oauthCount = add1 $oauthCount -}}
{{- if $server.insecureHTTP -}}{{ fail (printf "mcp.servers[%s].insecureHTTP is invalid for oauth" $server.name) }}{{- end -}}
{{- range $scope := $server.auth.oauth.scopes -}}{{- if or (eq (trim $scope) "") (regexMatch "[\x00-\x1f\x7f]" $scope) -}}{{ fail (printf "mcp.servers[%s].auth.oauth.scopes must be non-blank and contain no control characters" $server.name) }}{{- end -}}{{- end -}}
{{- if eq $server.auth.oauth.client.mode "preregistered" -}}
{{- $clientID := $server.auth.oauth.client.preregistered.id -}}
{{- if or (eq (trim $clientID) "") (regexMatch "[\x00-\x1f\x7f]" $clientID) -}}{{ fail (printf "mcp.servers[%s].auth.oauth.client.preregistered.id must be non-blank and contain no control characters" $server.name) }}{{- end -}}
{{- $_ := set $ownedEnv (printf "MECATL_MCP_%s_CLIENT_SECRET" $envBase) true -}}
{{- end -}}
{{- $trust := $server.auth.oauth.trust | default dict -}}
{{- $caSecret := $trust.caSecret | default dict -}}
{{- if or $caSecret.secretName $caSecret.key -}}
{{- $_ := required (printf "mcp.servers[%s].auth.oauth.trust.caSecret.secretName is required when mcp.servers[%s].auth.oauth.trust.caSecret.key is set" $server.name $server.name) $caSecret.secretName -}}
{{- $_ := required (printf "mcp.servers[%s].auth.oauth.trust.caSecret.key is required when mcp.servers[%s].auth.oauth.trust.caSecret.secretName is set" $server.name $server.name) $caSecret.key -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if and (gt $oauthCount 0) (gt $staticCount 0) -}}{{ fail "mcp.servers staticBearer is unsupported with broker OAuth" }}{{- end -}}
{{- $callbackURL := trim .Values.mcp.broker.callbackURL -}}
{{- if and (gt $oauthCount 0) (not .Values.oidc.enabled) -}}{{ fail "mcp OAuth broker requires oidc.enabled=true for verified broker-control caller identity" }}{{- end -}}
{{- if and (gt $oauthCount 0) (eq $callbackURL "") -}}{{ fail "mcp.broker.callbackURL is required with an OAuth MCP server" }}{{- end -}}
{{- if and (ne $callbackURL "") (eq $oauthCount 0) -}}{{ fail "mcp.broker.callbackURL requires at least one OAuth MCP server" }}{{- end -}}
{{- range $env := .Values.extraEnv -}}
{{- if and (hasKey $env "name") (hasKey $ownedEnv $env.name) -}}{{ fail (printf "extraEnv name %q collides with an MCP authentication environment variable owned by the chart" $env.name) }}{{- end -}}
{{- end -}}
{{- end -}}

{{/* Strict runtime operator profile. OAuth routes select broker authority; an empty
server list explicitly selects global mode. */}}
{{- define "mecak8s.mcpOAuthSettings" -}}
{{- if not .Values.mcp.servers -}}
mcp:
  mode: global
{{- else }}
mcp:
{{- if .Values.mcp.broker.callbackURL }}
  mode: broker
  broker:
    callback_url: {{ .Values.mcp.broker.callbackURL | quote }}
{{- with .Values.mcp.broker.signingKey }}{{- if .secretName }}
{{- $dir := include "mecak8s.mcpSigningKeyDir" $ }}
    signing_key_file: {{ printf "%s/signing-key/%s" $dir .key | quote }}
{{- with .fallbacks }}
    fallback_key_files:
{{- range $i, $ref := . }}
      - {{ printf "%s/fallback-%d/%s" $dir $i $ref.key | quote }}
{{- end }}
{{- end }}
{{- end }}{{- end }}
{{- end }}
  servers:
{{- range $server := .Values.mcp.servers }}
{{- if or (eq $server.auth.mode "oauth") (eq $server.auth.mode "none") }}
    - name: {{ $server.name | quote }}
      url: {{ $server.url | quote }}
      auth:
        mode: {{ if eq $server.auth.mode "oauth" }}oauth{{ else }}none{{ end }}
{{- if eq $server.auth.mode "oauth" }}
        oauth:
{{- if not (and $server.auth.oauth.upstream (eq $server.auth.oauth.upstream.mode "oauth2")) }}
          issuer: {{ $server.auth.oauth.issuer | quote }}
{{- end }}
{{- if $server.auth.oauth.upstream }}
          upstream:
            mode: {{ $server.auth.oauth.upstream.mode }}
{{- if eq $server.auth.oauth.upstream.mode "oauth2" }}
            oauth2:
              authorization_endpoint: {{ $server.auth.oauth.upstream.oauth2.authorizationEndpoint | quote }}
              token_endpoint: {{ $server.auth.oauth.upstream.oauth2.tokenEndpoint | quote }}
{{- end }}
{{- end }}
          client:
            mode: {{ $server.auth.oauth.client.mode }}
{{- if eq $server.auth.oauth.client.mode "preregistered" }}
            preregistered:
              id: {{ $server.auth.oauth.client.preregistered.id | quote }}
              secret_env: {{ printf "MECATL_MCP_%s_CLIENT_SECRET" (upper $server.name) }}
{{- else if eq $server.auth.oauth.client.mode "cimd" }}
            cimd:
              document_url: {{ $server.auth.oauth.client.cimd.documentURL | quote }}
{{- else }}
            dcr:
              discovery_url: {{ $server.auth.oauth.client.dcr.discoveryURL | quote }}
{{- end }}
          scopes: {{ toJson $server.auth.oauth.scopes }}
          request_refresh_token: {{ default false $server.auth.oauth.requestRefreshToken }}
          network:
            additional_origins: {{ toJson $server.auth.oauth.network.additionalOrigins }}
            private_origins: {{ toJson $server.auth.oauth.network.privateOrigins }}
            max_redirects: {{ $server.auth.oauth.network.maxRedirects }}
{{- if $server.auth.oauth.tools }}
          tools:
{{- range $server.auth.oauth.tools }}
            - name: {{ .name | quote }}
              description: {{ .description | quote }}
              input_schema: {{ .inputSchema | toJson }}
              read_only: {{ default false .readOnly }}
{{- end }}
{{- end }}
{{- with ($server.auth.oauth.trust | default dict) }}{{- if or (.caSecret | default dict).secretName .allowPrivateAddresses }}
          trust:
{{- if (.caSecret | default dict).secretName }}
            ca_file: {{ printf "%s/%s/%s" (include "mecak8s.mcpServerCADir" $) (lower $server.name) .caSecret.key | quote }}
{{- end }}
            allow_private_addresses: {{ default false .allowPrivateAddresses }}
{{- end }}{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end -}}
