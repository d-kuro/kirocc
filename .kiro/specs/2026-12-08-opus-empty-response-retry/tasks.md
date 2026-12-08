# Opus Empty Response Retry Implementation Plan

> **For agentic workers:** execução nativa (skill `executing-plans`), TDD por task. Steps usam checkbox (`- [ ]`).

**Goal:** Diagnosticar e configurar o retry das respostas vazias (só raciocínio) para que mais delas se recuperem dentro do kirocc, sem 502 para o cliente.

**Architecture:** O `stopReason` do Kiro e a origem do raciocínio passam a ir para o log. Uma política `emptyRetryPolicy` (modo e espera), configurada por flag e variável de ambiente, decide como `executeRetry` e `runServerToolsWithRetry` repetem uma resposta vazia. Um log de resultado por requisição permite comparar os modos em uso real.

**Tech Stack:** Go 1.27, `encoding/json/v2`, `log/slog`, testes com `httptest`.

**Spec:** `.kiro/specs/2026-12-08-opus-empty-response-retry/bugfix.md` e `design.md` desta pasta.

## Aprovação

- `bugfix.md` e `design.md` aprovados pelo usuário em 08/12/2026.
- Execução destas tasks aprovada antecipadamente pelo usuário em 08/12/2026, com as condições: não commitar direto no `main`, não aplicar no serviço local, testar em outra porta, abrir PR no fork com as evidências de teste no descritivo.
- Captura em `-debug` (R3) autorizada pelo usuário, só quando for usada, com log em `/tmp` apagado no fim.

## Global Constraints

- Modos: `immediate` (padrão), `delayed`, `nudge`. Flag `-empty-retry-mode`, variável `KIROCC_EMPTY_RETRY_MODE`.
- Espera: flag `-empty-retry-delay`, variável `KIROCC_EMPTY_RETRY_DELAY`, padrão `1s`, permitido de `0` a `10s`.
- Texto exato da instrução do modo `nudge`:
  `<system-reminder>Your previous reply to this message ended without any visible text or tool call. Reply now: write your answer to the user as text, or call the next tool.</system-reminder>`
- `invalidStateEvent` repetível continua zerando o `conversationId` em qualquer modo (U5).
- Nenhum conteúdo de prompt ou de raciocínio nos logs fora do `-debug` (R2, R3).
- Gates do projeto: `go vet ./...`, `golangci-lint run ./...`, `CGO_ENABLED=1 CC=clang go test -race ./...`, `go fix ./...` e `go mod tidy` sem diff nos arquivos da branch.

## Review Focus

1. Cliente cancela a requisição durante a espera do retry: nenhuma segunda chamada ao Kiro. Teste em T3.
2. `KIROCC_EMPTY_RETRY_MODE` inválido (`fast`) ou espera fora da faixa (`11s`, `-1s`): falha na inicialização com mensagem clara. Teste em T2.
3. Resposta vazia na primeira tentativa e erro HTTP do Kiro na segunda: segue o caminho de erro atual, e o log de resultado registra `failed`. Teste em T3.
4. `nudge` com mensagem atual só de tool result (conteúdo vazio): a instrução vira o conteúdo, sem quebrar o payload. Teste em T3.
5. Loop de server tools com várias rodadas na segunda execução: a instrução entra só na primeira rodada. Teste em T4.

---

### Task 1: diagnóstico no log (R1, R2)

**Files:**
- Modify: `internal/kiroproto/eventstream.go` (`Event.StopReason`, ramo `EventMetadata`)
- Modify: `internal/respconv/accumulator.go`, `event_processor.go`, `streaming.go`, `nonstreaming.go` (`UpstreamStopReason`, `ThinkingFromTags`; o `metadataEvent` é tratado em `event_processor.go`, adicionado à lista durante a execução)
- Modify: `internal/app/messages/response.go` (log `empty visible end_turn detected`, caminhos streaming e não streaming)
- Test: `internal/kiroproto/eventstream_test.go`, `internal/respconv/accumulator_test.go` (ou o arquivo de teste existente mais próximo), `internal/server` (teste de log)

**Interfaces:**
- Produces: `kiroproto.Event.StopReason string`; `(*SSEWriter).UpstreamStopReason() string`, `(*SSEWriter).ThinkingFromTags() bool`, e os mesmos métodos em `*NonStreamingAccumulator`.

- [ ] **Step 1: testes que falham**
  - `TestParseStream_MetadataStopReason`: frame `metadataEvent` com `{"stopReason":"END_TURN","tokenUsage":{...}}` → `Event.StopReason == "END_TURN"`.
  - `TestAccumulator_UpstreamStopReasonAndTags`: evento de metadata com `MAX_TOKENS` → `UpstreamStopReason() == "MAX_TOKENS"`; texto `<thinking>x</thinking>` → `ThinkingFromTags() == true`; só `reasoningContentEvent` → `false`.
  - `TestE2E_EmptyVisibleEndTurn_LogsDiagnostics`: cliente que devolve só raciocínio duas vezes; o log `empty visible end_turn detected` contém `upstream_stop_reason` e `thinking_from_tags`, e não contém o texto do raciocínio.
- [ ] **Step 2:** rodar os três → FAIL.
- [ ] **Step 3:** implementar. `UpstreamStopReason` é um campo novo do acumulador, separado de `StopReason` (que significa parada local).
- [ ] **Step 4:** rodar → PASS; `go test -race` nos pacotes tocados → PASS.
- [ ] **Step 5:** commit `feat(respconv): log the Kiro stop reason on empty responses`.

**Aceite:** R1 e R2 (os campos `model`, `effort`, `attempt` e `retry_mode` vão no log de resultado da T3; desvio registrado no design abaixo).

### Task 2: configuração do modo de retry (R4, R5)

**Files:**
- Modify: `internal/config/config.go` (campos, padrões, `ApplyEnvOverrides`, `Validate`)
- Modify: `cmd/kirocc/main.go` (`parseFlags`, `buildServer`)
- Modify: `internal/server/server.go` (`WithEmptyRetry`)
- Modify: `internal/app/messages/service.go` (`emptyRetryPolicy`, `WithEmptyRetry`)
- Modify: `README.md` (tabela de flags e de variáveis)
- Test: `internal/config/config_test.go`, `cmd/kirocc/main_test.go`

**Interfaces:**
- Produces: `config.EmptyRetryImmediate/Delayed/Nudge` (`string`), `Config.EmptyRetryMode string`, `Config.EmptyRetryDelay time.Duration`; `server.WithEmptyRetry(mode string, delay time.Duration) ServerOption`; `messages.WithEmptyRetry(mode string, delay time.Duration) Option`; campo `Service.emptyRetry emptyRetryPolicy{mode string; delay time.Duration}`.

- [ ] **Step 1: testes que falham**
  - Padrões: `immediate` e `1s`.
  - `KIROCC_EMPTY_RETRY_MODE=nudge` e `KIROCC_EMPTY_RETRY_DELAY=2s` sobrescrevem.
  - `Validate` rejeita modo `fast`, espera `11s` e `-1s`, com mensagem contendo o nome da opção.
  - `parseFlags` lê `-empty-retry-mode delayed -empty-retry-delay 500ms`.
- [ ] **Step 2:** rodar → FAIL.
- [ ] **Step 3:** implementar no padrão de `KeepAliveInterval`.
- [ ] **Step 4:** rodar → PASS.
- [ ] **Step 5:** commit `feat(config): add empty response retry mode and delay`.

**Aceite:** R4 e R5 (padrão `immediate`).

### Task 3: retry por modo no caminho normal (R4, R6, R8, U4, U5)

**Files:**
- Modify: `internal/app/messages/execute.go` (`executeRetry`)
- Test: `internal/server/e2e_empty_retry_test.go` (novo)

**Interfaces:**
- Consumes: `Service.emptyRetry` da T2.
- Produces: `const emptyRetryNudge` (texto da Global Constraints); `func (p emptyRetryPolicy) prepare(ctx context.Context, payload *kiroproto.Payload) error` (espera e aplica o modo; devolve `ctx.Err()` se cancelado); log `empty response retry outcome` com `outcome`, `retry_mode`, `delay`, `model`, `thinking`.

- [ ] **Step 1: testes que falham**, com um cliente falso que guarda os payloads recebidos (vazio na 1ª chamada, texto na 2ª):
  - `immediate`: 2º payload sem `conversationId`; sem instrução; resposta 200 com o texto; log `outcome=recovered retry_mode=immediate`.
  - `delayed` (espera de 30 ms): 2º payload com o mesmo `conversationId`; a 2ª chamada acontece ao menos 30 ms depois da 1ª; sem instrução.
  - `nudge`: 2º payload com o mesmo `conversationId` e o `content` terminando com `emptyRetryNudge`; 1º payload sem a instrução.
  - `nudge` com mensagem atual só de tool result: o `content` do 2º payload é a instrução.
  - Vazio duas vezes: 502 `upstream returned empty response` (repetível, como hoje) e log `outcome=failed`.
  - Vazio e depois `UpstreamError` 400: segue o caminho de erro atual; log `outcome=failed`.
  - `invalidStateEvent` `CONTENT_LENGTH_EXCEEDS_THRESHOLD` com modo `nudge`: 2º payload sem `conversationId` e sem instrução (U5).
  - Contexto cancelado durante a espera de 1 s: só uma chamada ao cliente.
- [ ] **Step 2:** `go test ./internal/server/ -run TestE2E_EmptyRetry -count=1` → FAIL.
- [ ] **Step 3:** implementar em `executeRetry`, separando o motivo `retryReasonEmptyVisibleEndTurn` dos motivos de `invalidStateEvent`.
- [ ] **Step 4:** rodar → PASS; suíte completa → PASS (os testes atuais de resposta vazia continuam passando com o padrão `immediate`).
- [ ] **Step 5:** commit `feat(messages): configurable retry for empty responses`.

**Aceite:** R4, R6, R8, U1 a U5 no caminho normal.

### Task 4: retry por modo no loop de server tools (R7)

**Files:**
- Modify: `internal/app/messages/handler.go` (`runServerToolsWithRetry`)
- Modify: `internal/app/messages/servertool.go` (`serverToolOrchestrator`: campo `retryNudge string`, aplicado e limpo em `buildPayload`)
- Test: `internal/server/e2e_empty_retry_test.go`

**Interfaces:**
- Consumes: `emptyRetryPolicy`, `emptyRetryNudge` e o log de resultado da T3.

- [ ] **Step 1: testes que falham**, com uma requisição de tool search (`toolSearchStreamingRequest`) e cliente vazio-depois-texto:
  - `delayed`: a 2ª execução acontece depois da espera; log `outcome=recovered`.
  - `nudge`: a 1ª rodada da 2ª execução tem a instrução; uma 2ª rodada (ToolSearch e depois texto) não tem.
  - Vazio duas vezes: 502 como hoje e `outcome=failed`.
- [ ] **Step 2:** rodar → FAIL.
- [ ] **Step 3:** implementar reaproveitando `emptyRetryPolicy` (espera) e o campo `retryNudge` do orquestrador (instrução só na primeira rodada).
- [ ] **Step 4:** rodar → PASS; suíte completa → PASS.
- [ ] **Step 5:** commit `feat(messages): apply the empty retry mode to the server-tool loop`.

**Aceite:** R7.

### Task 5: validação local em outra porta

- [ ] **Step 1:** build em `/tmp/kirocc-pr-retry`; subir três instâncias com a API key, uma por modo, nas portas 3464 (`immediate`), 3465 (`delayed`) e 3466 (`nudge`). O serviço na 3456 não é tocado.
- [ ] **Step 2:** em cada porta, `curl` com `claude-sonnet-5-5` e com `claude-opus-5-5` → 200 (regressão: respostas normais não passam pelo retry).
- [ ] **Step 3:** em cada porta, uma sessão curta do `claude -p` com Opus 5.5 → resposta normal; o log mostra o modo ativo no início (`empty retry policy`, ver T2).
- [ ] **Step 4:** registrar que respostas vazias reais não podem ser forçadas sob demanda; a comparação de taxas (R9) é feita depois do merge, em uso real, conforme o design.
- [ ] **Step 5:** parar as instâncias e apagar binário e logs temporários.

### Task 6: painel final e PR

- [ ] **Step 1:** gates do projeto sobre a branch.
- [ ] **Step 2:** snapshot e os 7 revisores em paralelo.
- [ ] **Step 3:** corrigir bloqueantes e repetir o painel inteiro, se preciso.
- [ ] **Step 4:** push e PR no fork com as evidências.

### Depois do merge (fora deste PR, R9)

- [ ] Coletar a linha de base com `immediate` e os logs novos.
- [ ] Rodar com `delayed` até 30 casos ou mais; depois com `nudge`.
- [ ] Escolher o modo, mudar o padrão em um PR novo e registrar os números aqui.

---

## Checklist

- [x] T1 diagnóstico no log (`d65f028`)
- [x] T2 configuração (`bc1b2c7`)
- [x] T3 retry no caminho normal (`7ea64be`)
- [x] T4 retry no loop de server tools (`feed464`)
- [x] T5 validação local
- [x] T6 painel final e PR
- [ ] R9 escolha do modo padrão (depois do merge)

## Execução

- Método: nativo, nesta sessão, TDD por task.
- Testes ao vivo nas portas 3464 a 3466; o serviço systemd na 3456 não é alterado.

## Painel final (projeção)

- Escopo: diff `main...fix/opus-empty-response-retry` e esta Kiro Spec.
- Snapshot ID: receita de `quality-gates.md` com a terceira linha adaptada para `git diff --no-color --binary main...HEAD`.
- Revisores: os 7 do `quality-gates.md`.
- Bloqueia: qualquer `FAIL` ou `BLOCKED`; arquivo fora da lista abaixo.
- Arquivos previstos: `internal/kiroproto/eventstream.go` e teste, `internal/respconv/accumulator.go`, `event_processor.go`, `streaming.go`, `nonstreaming.go` e `event_accumulator_test.go`, `internal/config/config.go` e teste, `cmd/kirocc/main.go` e teste, `internal/server/server.go`, `internal/app/messages/service.go`, `execute.go`, `handler.go`, `servertool.go`, `response.go`, `stream_session.go`, `capture.go` (os dois últimos adicionados após o painel 1), `internal/server/e2e_empty_retry_test.go`, `README.md` e esta pasta.

## Git

- Repositório: `github.com/manueltusset/kirocc`. Base: `main` em `054d7ce`.
- Branch: `fix/opus-empty-response-retry` (worktree `../kirocc-empty-retry`).
- Commits: Conventional Commits.
- PR: contra `manueltusset/kirocc:main`. Independente do PR de tradução de erros; podem ter conflito pequeno em `execute.go` e `servertool.go`, resolvido no merge do segundo.

### Draft do PR

**Título:** `feat: configurable retry for thinking-only empty responses`

**Descrição:** problema com os números do log; modos e flags; diagnóstico novo; padrão sem mudança de comportamento; plano de validação R9; evidências; riscos; rollback.

## Riscos e rollback

- Ver `design.md`. Rollback: `git revert -m 1 <merge>` e rebuild; trocar de modo não precisa de rebuild.

## Evidências

### Desvios em relação ao design (registrados)

- R2: `thinking_from_tags` e `upstream_stop_reason` vão no log `empty visible end_turn detected`; `model`, `thinking`, `retry_mode` e `delay` vão no log novo `empty response retry outcome`, porque só `executeRetry` e `runServerToolsWithRetry` conhecem o modo. O número da tentativa já existe no log de captura (`attempt`) em `-debug`.
- `emptyRetryPolicy`, `emptyRetryNudge`, `prepare`, `wait`, `appendNudge` e `logOutcome` ficam em `internal/app/messages/service.go` (arquivo previsto), não num arquivo novo.
- (Substituído após o painel 1) A primeira versão usava uma constante `reasonUpstreamCallFailed` para distinguir falha de recuperação. Ela cobria só a falha HTTP; foi removida e trocada pelo sinal abaixo.
- Loop de server tools no modo `immediate`: mantém o comportamento atual (repete na hora, sem zerar o `conversationId`, porque o orquestrador reconstrói o payload). Só `delayed` e `nudge` mudam algo nesse caminho.
- No log do loop de server tools, `thinking` é `true` quando há effort resolvido (`buildOpts.Effort != ""`), porque o orquestrador não guarda o booleano de thinking.

### TDD (RED antes de GREEN)

| Task | RED | GREEN |
|---|---|---|
| T1 | `e.StopReason undefined`, `acc.UpstreamStopReason undefined`, `ThinkingFromTags undefined`; log sem `upstream_stop_reason` e `thinking_from_tags` | `ok` em `kiroproto`, `respconv`, `server` |
| T2 | `undefined: EmptyRetryImmediate` (build failed) | `ok` em `config` e `cmd/kirocc` |
| T3 | `retry conversationId = "", want "test-session"`; `retry after 35µs, want at least 30ms`; nudge ausente; `outcome` ausente; `calls = 2, want 1` no cancelamento | 6 testes `TestE2E_EmptyRetry_*` PASS |
| T4 | `retry after 96µs, want at least 30ms`; nudge ausente na rodada 1; `outcome=recovered` com erro HTTP na 2ª execução | `TestE2E_EmptyRetry_ServerTool` (3 subtestes) e `TestE2E_EmptyRetry_ServerToolUpstreamErrorIsFailed` PASS |

### Gates (branch `fix/opus-empty-response-retry`, `feed464`)

- `CGO_ENABLED=1 CC=clang go test -race ./...`: todos os pacotes `ok`.
- `golangci-lint run ./...` (v2.15.0): `0 issues.`
- Saída completa no pacote do painel.

### Teste ao vivo (portas 3464 a 3466, API key, serviço da 3456 intocado)

| Porta | Modo (log `empty retry policy`) | `curl` Sonnet 5.5 | `curl` Opus 5.5 | `claude -p` Opus 5.5 ("17 vezes 23") |
|---|---|---|---|---|
| 3464 | `mode=immediate delay=1s` | 200 `ok` | 200 `ok` | `391`, 5,1 s, 0 respostas vazias |
| 3465 | `mode=delayed delay=1s` | 200 `ok` | 200 `ok` | `391`, 6,1 s, 0 respostas vazias |
| 3466 | `mode=nudge delay=1s` | 200 `ok` | 200 `ok` | `391`, 5,4 s, 0 respostas vazias |

Respostas vazias reais não podem ser provocadas sob demanda (cerca de 5% das requisições do Opus com raciocínio, sem padrão conhecido). O comportamento de cada modo diante de uma resposta vazia está coberto pelos testes de servidor; a comparação de taxas (R9) é feita depois do merge, em uso real.

Instâncias paradas; binário, logs e diretórios temporários apagados.

### Painel final, rodada 1 (snapshot `20295e40ac323d9e`)

A primeira tentativa foi interrompida pela queda da sessão (os 7 revisores terminaram sem parecer) e foi repetida uma vez, com contexto limpo, sobre o mesmo snapshot.

| Revisor | Status |
|---|---|
| `manuca_spec_correctness` | FAIL |
| `manuca_security_operations` | FAIL |
| `manuca_simplicity` | FAIL |
| `manuca_best_practices` | FAIL |
| `manuca_clean_code` | PASS |
| `manuca_overengineering` | PASS |
| `manuca_complexity` | PASS |

Achados bloqueantes e correções:

1. **`immediate` esperava 1 s no loop de server tools** (4 revisores). `runServerToolsWithRetry` chamava `wait` sem checar o modo. Correção: `wait` só espera em `delayed`/`nudge` (`keepsConversation()`), e o handler usa `nudges()`; a decisão de modo fica toda em `emptyRetryPolicy`. Testes: `TestE2E_EmptyRetry_Modes/immediate` agora roda com espera de 300 ms e exige que ela seja ignorada; novo `TestE2E_EmptyRetry_ServerToolImmediateDoesNotWait`.
2. **`outcome=recovered` em retries que terminaram em erro** (corretude). `callAndHandle` e `orch.run` devolvem `""` também depois de escrever um erro final. Correção: o resultado vem de `retryOutcome`, que usa `streamSession.WroteFinalError()` (streaming) ou um `statusRecorder` (não streaming) e marca `canceled` quando o contexto termina; `reasonUpstreamCallFailed` foi removida. Teste: `TestE2E_EmptyRetry_FailedWhenRetryEndsInStreamError` (caminho normal e server tools).
3. **R2 incompleto** (corretude). O log `empty visible end_turn detected` passa a ter `attempt`, `model` e `effort`; o log do loop de server tools ganha `thinking_chars`, `thinking_from_tags`, `upstream_stop_reason`, `attempt`, `model` e `effort` (`serverToolOrchestrator.emptyDiag`). O log de resultado troca `thinking` por `effort` e só mostra `delay` nos modos que esperam. Testes: `TestE2E_EmptyVisibleEndTurn_LogsDiagnostics` e `TestE2E_EmptyRetry_ServerToolDetectionLogsDiagnostics`.
4. **`stopReason` fora da captura de debug (R3)** (corretude). `upstreamCapturedEvent` ganha `stop_reason`. Teste: `TestE2E_EmptyVisibleEndTurn_LogsDiagnostics` exige `"stop_reason":"END_TURN"` na captura.

Sugestões adotadas: modo vazio normalizado para `immediate` em `WithEmptyRetry` e em `messages.New` (removido `modeName`); variável local renomeada para `isEmptyRetry`; comentários de `callAndHandle` e `executeWithRetry` atualizados; resultado `canceled` quando o cliente desiste durante a espera; teste de cancelamento mais curto e sem `sleep` fixo (espera o handler terminar com `srv.Close()`).

Sugestões não adotadas: tipo nomeado para os modos (os vizinhos usam primitivos); extrair o `if session != nil` de erro final em helper (código pré-existente, fora do escopo); realinhar a tabela inteira do README.

### Painel final, rodada 2 (snapshot `790bc686db627276`)

| Revisor | Status |
|---|---|
| `manuca_spec_correctness` | FAIL |
| `manuca_security_operations` | PASS |
| `manuca_clean_code` | PASS |
| `manuca_simplicity` | PASS |
| `manuca_overengineering` | PASS |
| `manuca_complexity` | PASS |
| `manuca_best_practices` | PASS |

Achado bloqueante: o resultado do retry sem streaming (`statusRecorder`) não tinha teste, e todos os testes de resultado usavam `"stream":true`. Correção: `TestE2E_EmptyRetry_NonStreamingOutcome` (caminho normal e server tools; `recovered`, erro HTTP e erro de stream). Verificação por mutação: com o `statusRecorder` desligado nos dois caminhos, os 4 casos `failed` falham.

Sugestões adotadas: `statusRecorder.Unwrap()`; teste de cancelamento determinístico (cancela quando o servidor fecha o corpo da primeira tentativa; 0 falhas em 20 execuções com `-race`).

### Painel final, rodada 3 (snapshot `cefb180048c8a890`)

| Revisor | Status |
|---|---|
| `manuca_spec_correctness` | PASS |
| `manuca_security_operations` | PASS |
| `manuca_clean_code` | PASS |
| `manuca_simplicity` | PASS |
| `manuca_overengineering` | PASS |
| `manuca_complexity` | PASS |
| `manuca_best_practices` | FAIL |

Achado bloqueante: no loop de server tools o atributo `model` dos logs de detecção e de resultado usava o modelo pedido pelo cliente (`claude-opus-5-5`), enquanto o caminho normal e os logs existentes (`logRequest`, captura) usam o modelo resolvido do Kiro (`claude-opus-5.5`). A mesma métrica ficaria dividida em dois nomes. Correção: os dois logs do loop usam `buildOpts.ModelID`. Testes: `TestE2E_EmptyRetry_ServerToolDetectionLogsDiagnostics` e `TestE2E_EmptyRetry_ServerTool/delayed_waits_and_recovers` passam a exigir `"model":"claude-opus-5.5"` (RED confirmado antes da correção).

Correção de texto desta spec: o log de detecção traz `attempt`, `model` e `effort`, e o de resultado traz `effort` (não `thinking`); `retryNudge` é `bool`. As notas anteriores que dizem o contrário foram superadas pela rodada 1.

### Painel final, rodada 4 (snapshot `53f0d6618998dd41`)

| Revisor | Status |
|---|---|
| `manuca_spec_correctness` | PASS |
| `manuca_security_operations` | PASS |
| `manuca_clean_code` | PASS |
| `manuca_simplicity` | PASS |
| `manuca_overengineering` | PASS |
| `manuca_complexity` | PASS |
| `manuca_best_practices` | PASS |

Sugestões não bloqueantes registradas para depois (não aplicadas para não invalidar o snapshot aprovado): extrair um helper único para o `statusRecorder` + cálculo de `failed` + `logOutcome` (hoje duplicado em `executeRetry` e `runServerToolsWithRetry`) e criá-lo só no retry de resposta vazia; levar `attempt`/`effort` no `invocation` em vez do parâmetro `emptyDiag`; alinhar a tabela de flags do README; mover o log `empty retry policy` para não separar as duas linhas de subida; no PR de R9, remover os modos que perderem a comparação.
