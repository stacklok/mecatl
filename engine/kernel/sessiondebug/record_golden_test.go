package sessiondebug_test

// wantSnapshot is the full Snapshot transcript of newFixture: one record of
// every kind, rendered without truncation.
const wantSnapshot = `created session=SES1111111111111111111111
root-instructions session=SES1111111111111111111111 blocks=1
  block "root" part[0]: "ROOT_INSTR_SENTINEL"
  block "root" part[1]: media(image inline bytes=20 mime="image/png")
  block "root" part[2]: media(document remote uri="https://example.test/doc.pdf" filename="doc.pdf" title="A doc")
user-instructions session=SES1111111111111111111111 blocks=1
  block "user" part[0]: "USER_INSTR_SENTINEL"
  block "user" part[1]: media(image inline bytes=20 mime="image/png")
  block "user" part[2]: media(document remote uri="https://example.test/doc.pdf" filename="doc.pdf" title="A doc")
tool-catalog session=SES1111111111111111111111 tools=2 names=["read_file" "exec"]
  tool "read_file": "TOOL_DESC_SENTINEL"
  tool "exec": "multi\nline"
model-binding session=SES1111111111111111111111 route="route" api="responses" model="model"
run-started id=SES1111111111111111111111:run:1
user-input id=SES1111111111111111111111:run:1:input:1 parts=3
  part[0]: "USER_TEXT_SENTINEL"
  part[1]: media(image inline bytes=20 mime="image/png")
  part[2]: media(document remote uri="https://example.test/doc.pdf" filename="doc.pdf" title="A doc")
effective-input run=SES1111111111111111111111:run:1 inputs=2
  input[0]: user-input SES1111111111111111111111:run:1:input:1
  input[1]: inline actor="harness" purpose="context" source="workspace file"
  input[1] part[0]: "EFFECTIVE_TEXT_SENTINEL"
  input[1] part[1]: media(image inline bytes=20 mime="image/png")
  input[1] part[2]: media(document remote uri="https://example.test/doc.pdf" filename="doc.pdf" title="A doc")
model-request id=SES1111111111111111111111:run:1:req:1
invocation-failure request=SES1111111111111111111111:run:1:req:1 class=transport
  explanation: "FAILURE_EXPLANATION_SENTINEL"
usage id=SES1111111111111111111111:usage:1 purpose="main" run=SES1111111111111111111111:run:1 request=SES1111111111111111111111:run:1:req:1 state=active buckets=1 [route="route" model="model" in=10 out=5]
model-request id=SES1111111111111111111111:run:1:req:2 retry-of=SES1111111111111111111111:run:1:req:1
model-response request=SES1111111111111111111111:run:1:req:2 terminal=normal stop-reason="stop" items=6 parts=3 calls=3 tools=["read_file" "exec" "skip"]
  item[0] reasoning[0]: "REASONING_SENTINEL"
  item[1] output[0]: "MODEL_TEXT_SENTINEL"
  item[2] refusal[0]: "REFUSAL_SENTINEL"
  item[3] call id="call-1" name="read_file" arguments="{\"x\":\"CALL_ARGS_SENTINEL\"}"
  item[4] call id="call-2" name="exec" arguments="{}"
  item[5] call id="call-3" name="skip" arguments="{}"
tool-invocation call=SES1111111111111111111111:run:1:req:2:call:1 name="read_file" prerequisites=0
  arguments: "{\"k\":\"TOOL_ARGS_SENTINEL\"}"
tool-disposition call=SES1111111111111111111111:run:1:req:2:call:1 outcome=returned status=success capture=complete parts=6
  output[0]: "TOOL_OUTPUT_SENTINEL"
  output[1]: media(image inline bytes=20 mime="image/png")
  output[2] json: "{\"v\":\"TOOL_JSON_SENTINEL\"}"
  output[3] resource-link: uri="urn:link" name="TOOL_RESOURCE_SENTINEL" mime="text/plain"
  output[4] resource: uri="urn:text" text="TOOL_RESOURCE_SENTINEL"
  output[5] resource: uri="urn:blob" blob-bytes=22
  diagnostic: "TOOL_DIAGNOSTIC_SENTINEL"
tool-invocation call=SES1111111111111111111111:run:1:req:2:call:2 name="exec" prerequisites=1
  arguments: "{\"k\":\"TOOL_ARGS_SENTINEL\"}"
tool-disposition call=SES1111111111111111111111:run:1:req:2:call:2 outcome=not-invoked reason=policy-rejected
tool-invocation call=SES1111111111111111111111:run:1:req:2:call:3 name="skip" prerequisites=0
  arguments: "{\"k\":\"TOOL_ARGS_SENTINEL\"}"
tool-disposition call=SES1111111111111111111111:run:1:req:2:call:3 outcome=indeterminate reason=timeout capture=truncated parts=1
  output[0]: "partial"
usage id=SES1111111111111111111111:usage:2 purpose="main" run=SES1111111111111111111111:run:1 request=SES1111111111111111111111:run:1:req:2 state=active buckets=1 [route="route" model="model" in=10 out=5]
usage id=SES1111111111111111111111:usage:2 state=withdrawn buckets=0
run-ended run=SES1111111111111111111111:run:1 reason=error
  explanation: "ENDING_EXPLANATION_SENTINEL"`
