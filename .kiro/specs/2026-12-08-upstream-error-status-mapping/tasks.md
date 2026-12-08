# Upstream Error Status Mapping Implementation Plan

> **For agentic workers:** execução nativa (skill `executing-plans`), TDD por task. Steps usam checkbox (`- [ ]`).

**Goal:** Traduzir os erros HTTP do Kiro para o status e o tipo de erro da API Anthropic, para que o Claude Code pare de repetir erros definitivos.

**Architecture:** `kiroclient.UpstreamError` passa a carregar `Reason` e `RetryAfter`. Uma função `upstreamCallError` no pacote `messages` faz a tradução, e os três pontos de chamada que respondem ao cliente a usam no lugar do 502 fixo.

**Tech Stack:** Go 1.27, `encoding/json/v2`, `net/http`, testes com `httptest`.

**Spec:** `.kiro/specs/2026-12-08-upstream-error-status-mapping/bugfix.md` e `design.md` desta pasta.

## Aprovação

- `bugfix.md` aprovado pelo usuário em 08/12/2026.
- `design.md` aprovado pelo usuário em 08/12/2026.
- Execução destas tasks aprovada antecipadamente pelo usuário em 08/12/2026, com as condições: não commitar direto no `main`, não aplicar no serviço local, testar em outra porta, abrir PR no fork com as evidências de teste no descritivo.

## Global Constraints

- Mensagem ao cliente: só o campo `message` do Kiro, no máximo 300 caracteres; nunca token, profile ARN ou corpo bruto (R8).
- Tipos de erro: `invalid_request_error`, `authentication_error`, `permission_error`, `rate_limit_error`, `api_error`.
- Mensagem de modelo inválido: `model "<requestedModel>" is not available for this Kiro account or organization`.
- Mensagens padrão: `upstream rejected the request`, `upstream authentication failed`, `upstream denied access`, `upstream rate limit exceeded`, `upstream API error`.
- Logs e mensagens técnicas em inglês, como no restante do código.
- Gates do projeto: `go vet ./...`, `golangci-lint run ./...`, `go test -race ./...`, `go fix ./...` e `go mod tidy` sem diff (mesmos passos do CI).

## Review Focus

1. Corpo de erro do Kiro que não é JSON (HTML de proxy, texto): mensagem padrão, sem vazar o corpo. Teste em T1.
2. `message` com mais de 300 caracteres: truncado. Teste em T2.
3. Erro que não é `*kiroclient.UpstreamError` (EOF, timeout, contexto cancelado): continua 502. Teste em T2.
4. Erro com headers SSE já enviados por keep-alive: evento `error` com o tipo traduzido. Teste em T3.
5. 403 sem corpo: `permission_error` com mensagem padrão. Teste em T2.

---

### Task 1: detalhes do erro AWS no `UpstreamError`

**Files:**
- Modify: `internal/kiroclient/aws_error.go` (`UpstreamError`, nova `parseAWSErrorDetails`)
- Modify: `internal/kiroclient/client.go` (ramos que criam `UpstreamError` com corpo)
- Test: `internal/kiroclient/aws_error_test.go`, `internal/kiroclient/client_test.go`

**Interfaces:**
- Produces: `UpstreamError.Reason string`, `UpstreamError.RetryAfter string`, `UpstreamError.Message string`.

Ajuste em relação ao design: o `message` do Kiro também vai para um campo `Message`, preenchido no cliente, para a camada `messages` não precisar ler o corpo de novo.

- [ ] **Step 1: testes que falham**
  - `TestParseAWSErrorDetails` em tabela: corpo `{"__type":"...#ValidationException","message":"Invalid model ID.","reason":"INVALID_MODEL_ID"}` → `("Invalid model ID.", "INVALID_MODEL_ID")`; corpo com `Message` maiúsculo → message lido; corpo sem `reason` → reason vazio; corpo `<html>` → `("", "")`; corpo vazio → `("", "")`.
  - Em `client_test.go`: servidor falso responde 400 com o corpo acima → `UpstreamError{Status:400, Reason:"INVALID_MODEL_ID", Message:"Invalid model ID."}`; responde 429 com `Retry-After: 7` (nas 3 tentativas) → `RetryAfter == "7"`.
- [ ] **Step 2:** `go test ./internal/kiroclient/ -run 'TestParseAWSErrorDetails|UpstreamError' -count=1` → FAIL (símbolo indefinido).
- [ ] **Step 3:** implementar `parseAWSErrorDetails(body string) (message, reason string)` e preencher `Message`, `Reason` e `RetryAfter` nos ramos com corpo (`RetryAfter` só no ramo 429/5xx).
- [ ] **Step 4:** mesmo comando → PASS; `go test -race ./internal/kiroclient/` → PASS.
- [ ] **Step 5:** commit `fix(kiroclient): keep the AWS error reason, message and Retry-After`.

**Aceite:** R1 a R3 dependem destes campos; U1 (retentativas internas) sem mudança nos testes existentes.

### Task 2: tradução `upstreamCallError`

**Files:**
- Modify: `internal/httpx/error.go` (constantes `ErrTypePermission`, `ErrTypeRateLimit`)
- Modify: `internal/app/messages/errors.go` (nova `upstreamCallError`)
- Test: `internal/app/messages/errors_test.go`

**Interfaces:**
- Consumes: campos da Task 1.
- Produces: `func upstreamCallError(err error, requestedModel string) (streamFinalError, string)`; o segundo retorno é o valor de `Retry-After` (vazio quando não se aplica). Ajuste em relação ao design: devolver a string em vez de `http.Header`, porque só há um header.

- [ ] **Step 1: teste que falha** `TestUpstreamCallError` em tabela, verificando `status`, `jsonType`, `sseType`, `jsonMessage`, `sseMessage` e o retry-after:
  - 400 + `INVALID_MODEL_ID`, modelo `claude-x-1` → 400, `invalid_request_error`, mensagem exata da Global Constraints com `claude-x-1`.
  - 400 + `Message:"bad field"` → 400, `invalid_request_error`, `bad field`.
  - 400 sem `Message` → `upstream rejected the request`.
  - 401 → 401 `authentication_error`; 403 → 403 `permission_error` `upstream denied access`.
  - 429 + `RetryAfter:"7"` → 429 `rate_limit_error`, retry-after `7`; 429 sem `Message` → `upstream rate limit exceeded`.
  - 404 → 400 `invalid_request_error`.
  - 500 e 503 → 502 `api_error` `upstream API error`, retry-after vazio.
  - `io.EOF` e `context.DeadlineExceeded` → 502 `api_error`.
  - `Message` com 400 caracteres → mensagem com 300 caracteres.
- [ ] **Step 2:** `go test ./internal/app/messages/ -run TestUpstreamCallError -count=1` → FAIL.
- [ ] **Step 3:** implementar com `errors.AsType[*kiroclient.UpstreamError]`, no padrão de `logUpstreamError`.
- [ ] **Step 4:** mesmo comando → PASS.
- [ ] **Step 5:** commit `fix(messages): map Kiro HTTP errors to Anthropic error types`.

**Aceite:** R1 a R5 e R8 no nível unitário.

### Task 3: usar a tradução nos três pontos de chamada

**Files:**
- Modify: `internal/app/messages/execute.go` (`callAndHandle`)
- Modify: `internal/app/messages/servertool.go` (chamadas de `GenerateAssistantResponse` nos caminhos streaming e não streaming)
- Test: `internal/server/e2e_response_test.go` (ou arquivo novo `internal/server/e2e_upstream_error_test.go`)

**Interfaces:**
- Consumes: `upstreamCallError` da Task 2.

- [ ] **Step 1: testes que falham** com `errorClient{err: &kiroclient.UpstreamError{Status:400, Reason:"INVALID_MODEL_ID", Message:"Invalid model ID."}}`:
  - `TestE2E_UpstreamInvalidModel_NonStreaming`: status 400, `error.type == "invalid_request_error"`, mensagem contém o `model` enviado.
  - `TestE2E_UpstreamInvalidModel_Streaming`: mesma coisa com `"stream": true` antes de qualquer keep-alive.
  - `TestE2E_UpstreamRateLimit_RetryAfter`: 429, `rate_limit_error`, header `Retry-After: 7` no caminho não streaming.
  - `TestE2E_UpstreamError_AfterKeepAlive`: com o servidor de keep-alive de `sse_keepalive_test.go` e um cliente que espera além do intervalo antes de devolver o erro 400, o corpo SSE contém um evento `error` com `"type":"invalid_request_error"`.
  - `TestE2E_UpstreamInvalidModel_ServerTool`: requisição com a tool de web search ou tool search, para passar pelo `servertool.go`, recebe 400.
- [ ] **Step 2:** `go test ./internal/server/ -run 'TestE2E_Upstream' -count=1` → FAIL (502 em vez de 400).
- [ ] **Step 3:** trocar o 502 fixo por `upstreamCallError(err, <req>.Model)` nos três pontos. No caminho JSON, escrever `Retry-After` antes de `httpx.WriteError`. No caminho SSE, só o corpo (limitação registrada no design).
- [ ] **Step 4:** `go test -race ./...` → PASS, incluindo os testes existentes de 502 para erro de rede (`errorClient{err: io.EOF}`).
- [ ] **Step 5:** commit `fix(messages): return translated upstream errors to the client`.

**Aceite:** R1 a R7 de ponta a ponta; U2 a U4 pela suíte atual.

### Task 4: validação local em outra porta e docs

**Files:**
- Modify: `README.md` (seção de erros ou de endpoints: uma linha sobre a tradução)

- [ ] **Step 1:** build em `/tmp/kirocc-pr-errors` e subir com a API key na porta 3462 (o serviço na 3456 não é tocado).
- [ ] **Step 2:** `curl` com `claude-haiku-4-5` (bloqueado pela organização) → 400 `invalid_request_error` com a mensagem do modelo, em uma única chamada ao Kiro no log.
- [ ] **Step 3:** `curl` com `claude-sonnet-5-5` → 200 (regressão).
- [ ] **Step 4:** `claude -p` contra a porta 3462 com `--model claude-haiku-4-5` → o Claude Code mostra o erro sem repetir (o log do kirocc tem uma única requisição).
- [ ] **Step 5:** parar a instância, apagar o binário e o log temporários; commit da doc `docs: describe upstream error translation`.

**Aceite:** critérios de sucesso do `bugfix.md` em uso real.

### Task 5: painel final e PR

- [ ] **Step 1:** gates do projeto (Global Constraints) sobre a branch; anexar a saída.
- [ ] **Step 2:** congelar o snapshot (receita abaixo) e rodar os 7 revisores em paralelo.
- [ ] **Step 3:** corrigir bloqueantes, se houver, e repetir o painel inteiro sobre o novo snapshot.
- [ ] **Step 4:** push da branch e PR no fork com o descritivo abaixo, preenchido com as evidências reais.

---

## Checklist

- [x] T1 detalhes do erro AWS (`099279b`)
- [x] T2 tradução (`858d5d3`)
- [x] T3 pontos de chamada (`fd7c405`)
- [x] T4 validação local e docs (`0b2a8ad`)
- [x] T5 painel final e PR

## Execução

- Método: nativo, nesta sessão, TDD por task (RED, verificação RED, GREEN, verificação GREEN, refactor quando houver).
- Testes ao vivo: instância temporária na porta 3462, com a API key de `~/.config/kirocc/env`. O serviço systemd na porta 3456 não é alterado.

## Painel final (projeção)

- Escopo: diff `main...fix/upstream-error-status-mapping` e esta Kiro Spec.
- Snapshot ID: receita de `quality-gates.md`, com a terceira linha adaptada para `git diff --no-color --binary main...HEAD`, porque o trabalho é commitado na branch. A adaptação é registrada nas evidências.
- Revisores: `manuca_spec_correctness`, `manuca_security_operations`, `manuca_clean_code`, `manuca_simplicity`, `manuca_overengineering`, `manuca_complexity`, `manuca_best_practices`.
- Bloqueia: qualquer `FAIL` ou `BLOCKED`; arquivo alterado fora da lista das tasks.
- Arquivos previstos: `internal/kiroclient/aws_error.go`, `internal/kiroclient/aws_error_test.go`, `internal/kiroclient/client.go`, `internal/kiroclient/client_test.go`, `internal/httpx/error.go`, `internal/app/messages/errors.go`, `internal/app/messages/errors_test.go`, `internal/app/messages/execute.go`, `internal/app/messages/servertool.go`, `internal/server/e2e_upstream_error_test.go`, `README.md` e esta pasta `.kiro/specs/2026-12-08-upstream-error-status-mapping/`.

## Git

- Repositório: `github.com/manueltusset/kirocc` (fork). Base: `main` em `054d7ce`.
- Branch: `fix/upstream-error-status-mapping`.
- Commits: Conventional Commits, como no histórico do projeto (`fix(scope): ...`).
- Issue: nenhuma no fork; referência à análise desta spec.
- PR: contra `manueltusset/kirocc:main` (não contra o upstream).

### Draft do PR

**Título:** `fix: translate Kiro HTTP errors instead of returning 502`

**Descrição:** objetivo; problema com os números do log (115 `INVALID_MODEL_ID` em 3 sessões, backoff de ~2 min); tabela de tradução; arquivos alterados; evidências (gates, testes novos, testes ao vivo na porta 3462, painel); riscos; rollback (`git revert` do merge).

## Riscos e rollback

- Riscos: ver `design.md`.
- Rollback: `git revert -m 1 <merge>` e rebuild do binário.

## Evidências

### Desvios em relação ao design (registrados)

- `UpstreamError` ganhou também `Message` (o `message` do Kiro), preenchido no cliente por `newUpstreamError`, para a camada `messages` não precisar ler o corpo de novo.
- `upstreamCallError` devolve o `Retry-After` como `string`, não `http.Header`, porque só há um header.
- `Retry-After` só é escrito no caminho JSON não streaming (`writeUpstreamCallError`). No streaming, o corpo do erro sai com o status certo, sem o header. Limitação prevista no design.
- R6: o keep-alive só começa depois que o Kiro responde (`streamSession.Start`), então um erro na primeira chamada sempre sai com o status HTTP certo. O caso de SSE já iniciado foi testado pelo loop de server tools (rodada 1 com ToolSearch, rodada 2 com erro): `TestE2E_UpstreamError_AfterStreamStarted`.

### TDD (RED antes de GREEN)

| Task | RED | GREEN |
|---|---|---|
| T1 | `ue.RetryAfter undefined`, `ue.Message undefined` (build failed) | `ok internal/kiroclient 24.677s` com `-race` |
| T2 | `undefined: upstreamCallError` | `ok internal/app/messages 1.017s` com `-race` |
| T3 | 5 testes `status = 502, want 400/429`; `AfterStreamStarted` também falha contra o `servertool.go` do `main` | 5 testes PASS |

### Gates do projeto (branch `fix/upstream-error-status-mapping`, `0b2a8ad`)

- `go vet ./...`: ok
- `golangci-lint run ./...` (v2.15.0): `0 issues.`
- `go mod tidy && git diff --exit-code go.mod go.sum`: sem diff
- `go fix ./...`: sem diff nos arquivos da branch. Ele sugere uma mudança em `internal/respconv/streaming_test.go` (`strings.Split` para `strings.SplitSeq`), código que veio do PR #131 já no `main`; fora do escopo, revertida e registrada como risco residual (o passo `go fix` do CI já falha no `main` do fork).
- `CGO_ENABLED=1 CC=clang go test -race ./...`: todos os pacotes `ok` (o gcc não está instalado; clang usado para o race detector)

### Teste ao vivo (porta 3462, API key, serviço da 3456 intocado)

| Caso | Resultado |
|---|---|
| `curl` `claude-haiku-4-5` (bloqueado), `stream:false` | `HTTP 400`, `invalid_request_error`, `model "claude-haiku-4-5" is not available for this Kiro account or organization` |
| `curl` `claude-haiku-4-5`, `stream:true` | `HTTP 400`, mesma mensagem |
| `curl` `claude-sonnet-5-5` (regressão) | `HTTP 200`, texto `ok` |
| `claude -p --model claude-haiku-4-5` com a branch | erro mostrado em **6,8 s**: `API Error: 400 model "claude-haiku-4-5" is not available...`; 6 requisições, todas `attempt 1/11` (o debug do Claude Code mostra que ele tenta de novo sem o beta de thinking e sem tools adiadas, e para) |
| `claude -p --model claude-haiku-4-5` com o `main` (linha de base, porta 3463) | erro só em **186,3 s**: `API Error: 502 upstream API error`; 11 requisições com backoff (1,5 s, 1,7 s, 2,9 s, 4,9 s, 9,5 s, 19,6 s, 35 s, 36,7 s, 36,8 s, 33,8 s) |

Instâncias de teste paradas; binários, logs e diretórios temporários apagados.

### Painel final, rodada 1 (snapshot `d40ec83d0cf8be28`)

| Revisor | Status |
|---|---|
| `manuca_spec_correctness` | FAIL |
| `manuca_security_operations` | FAIL |
| `manuca_simplicity` | FAIL |
| `manuca_best_practices` | FAIL |
| `manuca_clean_code` | PASS |
| `manuca_overengineering` | PASS |
| `manuca_complexity` | PASS |

Achado bloqueante comum aos quatro FAIL: `upstreamCallError` só mandava para 502 os status `>= 500`. O `kiroclient` devolve `UpstreamError{Status: 200}` quando o Kiro responde 200 com envelope de exceção (`ThrottlingException`, `InternalServerException`) e as retentativas internas se esgotam; esse erro transitório virava 400 `invalid_request_error`, que o cliente não repete. Viola o critério de sucesso 3 e R5.

Correções (commit `fix(messages): keep non-4xx upstream errors retryable`):

- `isDefinitiveClientError`: só 4xx, exceto 408 e 409, passam pela tradução; o resto fica 502 (`bugfix.md` R5 e tabela do `design.md` atualizados).
- Testes novos: 200 com `ThrottlingException`, 302, 408 e 409 em `TestUpstreamCallError` (RED confirmado antes da correção); `TestE2E_UpstreamTransientExceptionIn200_StaysRetryable`; truncamento com caracteres multibyte.
- Sugestões não bloqueantes adotadas: constantes `errTypePermission` e `errTypeRateLimit` no bloco de re-exports; `upstreamMessage` renomeada para `capUpstreamMessage` (sombreava um parâmetro); os dois retornos de 400 unificados; `readAll` com `io.ReadAll`; constante de mensagem sem escape.
- Sugestões não adotadas, com motivo: validar o formato do `Retry-After` (o valor vem de um header já parseado pelo cliente HTTP do Go, sem CR/LF; fica como melhoria futura); `RetryAfter` dentro de `newUpstreamError` (o design pede só no ramo 429/5xx); `retryAfter` como campo de `streamFinalError` (mudaria uma struct compartilhada sem ganho de comportamento).

### Painel final, rodada 2 (snapshot `db38279f9fbae4fc`)

| Revisor | Status |
|---|---|
| `manuca_spec_correctness` | PASS |
| `manuca_security_operations` | PASS |
| `manuca_clean_code` | PASS |
| `manuca_simplicity` | PASS |
| `manuca_overengineering` | PASS |
| `manuca_complexity` | PASS |
| `manuca_best_practices` | PASS |

Sugestões não bloqueantes registradas para depois (não aplicadas para não invalidar o snapshot aprovado):

- Testar o caminho "keep-alive já enviado, falha na 2ª tentativa de `callAndHandle`" (ramo `committed` de `WriteFinalError`); correto por inspeção.
- Enviar `Retry-After` também no streaming ainda não comprometido.
- Tratar 400 com exceção AWS de throttling como repetível (Kiro hoje manda throttling como 429).
- Redigir substrings `arn:aws:` na mensagem repassada ao cliente.
- Constante nomeada para `INVALID_MODEL_ID`; evitar o parse duplo do corpo no ramo 200.
