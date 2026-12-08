# Design: tradução dos erros HTTP do Kiro

Requisitos: `bugfix.md` desta pasta (R1 a R8, U1 a U4), aprovado em 08/12/2026.

## Base consultada

- Código do fork em `main` (`054d7ce`):
  - `internal/kiroclient/client.go`: `GenerateAssistantResponse` e os ramos que criam `UpstreamError`.
  - `internal/kiroclient/aws_error.go`: `UpstreamError`, `parseAWSExceptionType`, `normalizeAWSExceptionType`.
  - `internal/app/messages/errors.go`: `classifyUpstreamError`, `streamFinalError`, `logUpstreamError`.
  - `internal/app/messages/execute.go`: `callAndHandle`.
  - `internal/app/messages/servertool.go`: chamadas nas linhas ~152 (streaming) e ~427 (não streaming).
  - `internal/app/messages/stream_session.go`: `WriteFinalError`.
  - `internal/httpx`: `WriteError`, constantes `ErrType*`.
- Corpo de erro real do Kiro, do log: `{"__type":"com.amazon.kiro.runtimeservice#ValidationException","message":"Invalid model ID. Please select a different model to continue.","reason":"INVALID_MODEL_ID"}`.
- Tipos de erro da API Anthropic: `invalid_request_error` (400), `authentication_error` (401), `permission_error` (403), `not_found_error` (404), `rate_limit_error` (429), `api_error` (500/502), `overloaded_error` (529).
- Comportamento do Claude Code: repete 5xx e 429 com backoff (até 10 tentativas por padrão) e não repete 400, 401 e 403. Os intervalos observados no log (1,1 s até 39 s) confirmam a repetição do 502.

## Abordagem escolhida

Uma função única no pacote `messages` traduz o `error` devolvido por `GenerateAssistantResponse` em um `streamFinalError` (status, tipo e mensagem). Os três pontos de chamada passam a usar essa função em vez do 502 fixo. Como `streamFinalError` já é o valor que `WriteFinalError` e o caminho JSON usam, R6 (erro depois de o SSE começar) sai de graça: o `sseType` recebe o mesmo tipo.

### Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Tradução dentro do `kiroclient`, devolvendo um erro já no formato Anthropic | Mistura o cliente do Kiro com o formato da API de entrada. Hoje o `kiroclient` não conhece tipos Anthropic, e o `messages` já é a camada que faz essa ponte (`classifyUpstreamError`) |
| Tratar só `INVALID_MODEL_ID` | Deixa 429, 401, 403 e outros 400 como 502, com a mesma repetição inútil. O custo de cobrir a tabela inteira é o mesmo |
| Repassar o status do Kiro sem tradução | O 403 do Kiro vem sem corpo, e os tipos de erro do Kiro não são os da Anthropic. O Claude Code decide se repete pelo status e pelo tipo |

## Interfaces e contratos

### `internal/kiroclient/aws_error.go`

- `UpstreamError` ganha dois campos:
  - `Reason string`: o campo `reason` do corpo AWS (por exemplo `INVALID_MODEL_ID`), vazio se não houver.
  - `RetryAfter string`: valor do header `Retry-After` da resposta, vazio se não houver.
- Nova função `parseAWSErrorDetails(body string) (message, reason string)`: lê `message` (ou `Message`) e `reason` do corpo JSON e devolve vazio se não conseguir ler. `parseAWSExceptionType` continua igual.

### `internal/kiroclient/client.go`

- Nos ramos que criam `UpstreamError` com corpo (status 200 sem eventstream, 429/5xx e `default`), preencher `Reason` e `RetryAfter` (este só no ramo 429/5xx). O ramo 403 continua sem corpo.

### `internal/httpx/error.go`

- Novas constantes `ErrTypePermission = "permission_error"` e `ErrTypeRateLimit = "rate_limit_error"`.

### `internal/app/messages/errors.go`

```go
// upstreamCallError traduz o erro de GenerateAssistantResponse para a
// resposta enviada ao cliente. requestedModel é o modelo que o cliente pediu.
func upstreamCallError(err error, requestedModel string) (streamFinalError, http.Header)
```

Tabela de tradução (`UpstreamError.Status` e `Reason`):

| Kiro | Status | Tipo | Mensagem |
|---|---|---|---|
| 400 com `Reason == "INVALID_MODEL_ID"` | 400 | `invalid_request_error` | `model "<requestedModel>" is not available for this Kiro account or organization` |
| outros 400 | 400 | `invalid_request_error` | `message` do Kiro, ou `upstream rejected the request` |
| 401 | 401 | `authentication_error` | `upstream authentication failed` |
| 403 | 403 | `permission_error` | `upstream denied access` |
| 429 | 429 | `rate_limit_error` | `message` do Kiro, ou `upstream rate limit exceeded` |
| outros 4xx, exceto 408 e 409 | 400 | `invalid_request_error` | `message` do Kiro, ou `upstream rejected the request` |
| 5xx, 408, 409, status fora de 4xx (200 com envelope de exceção, 3xx), erro sem `UpstreamError` (rede, timeout) | 502 | `api_error` | `upstream API error` (como hoje) |

Revisão após o painel 1: a primeira versão mandava qualquer status abaixo de 500 para a tabela de 4xx. O `kiroclient` devolve `UpstreamError{Status: 200}` quando o Kiro responde 200 com um envelope de exceção (por exemplo, `ThrottlingException`) e as retentativas internas se esgotam; esse erro transitório virava 400. A função `isDefinitiveClientError` agora restringe a tradução aos 4xx definitivos. 408 e 409 também ficam 502, porque o SDK da Anthropic e o Claude Code os repetem.

- O header devolvido traz `Retry-After` só quando o status é 429 e o Kiro enviou o valor.
- Mensagem do Kiro: só o campo `message`, limitada a 300 caracteres. Nunca o corpo inteiro, o token ou o profile ARN (R8).

### Pontos de chamada

- `execute.go` `callAndHandle`, `servertool.go` (streaming e não streaming): trocam `newStreamFinalError(http.StatusBadGateway, errTypeAPI, "upstream API error")` por `upstreamCallError(err, <modelo pedido>)`.
- O modelo pedido é o `model` da requisição do cliente (`inv.req.Model` em `execute.go`, `o.req.Model` em `servertool.go`).
- No caminho JSON, o `Retry-After` é escrito com `w.Header().Set` antes do `httpx.WriteError`. No caminho SSE ainda não comprometido, `streamSession` precisa de um jeito de levar esse header. Se isso exigir mudar `WriteFinalError`, a versão mínima é aceitar o header só no caminho JSON e registrar a limitação (decisão na task).

## Arquivos e símbolos afetados

| Arquivo | Mudança |
|---|---|
| `internal/kiroclient/aws_error.go` | `UpstreamError.Reason`, `UpstreamError.RetryAfter`, `parseAWSErrorDetails` |
| `internal/kiroclient/client.go` | preencher os campos novos |
| `internal/httpx/error.go` | constantes novas |
| `internal/app/messages/errors.go` | `upstreamCallError` |
| `internal/app/messages/execute.go` | `callAndHandle` usa a tradução |
| `internal/app/messages/servertool.go` | os dois pontos usam a tradução |
| testes: `aws_error_test.go`, `errors_test.go`, testes de servidor | casos novos |

## Testes

- Unitário de `parseAWSErrorDetails`: corpo com `message` e `reason`, corpo sem `reason`, corpo inválido, corpo vazio.
- Unitário de `upstreamCallError` em tabela: cada linha da tabela de tradução, mais erro que não é `UpstreamError`, mais mensagem longa truncada.
- Servidor (streaming e não streaming) com cliente falso devolvendo `UpstreamError{Status: 400, Reason: "INVALID_MODEL_ID"}`: status 400, tipo `invalid_request_error`, mensagem com o modelo pedido.
- Servidor com 429 e `RetryAfter`: status 429, tipo `rate_limit_error`, header presente no caminho JSON.
- Regressão: os testes atuais de 502 para erro de rede continuam passando sem mudança (U1 a U4).

## Riscos

- **O Claude Code pode tratar algum tipo de forma inesperada.** Mitigação: a tabela usa só os tipos documentados da API Anthropic, e o teste ao vivo final confere o comportamento do Claude Code com modelo inválido.
- **429 passa a ser repetido pelo Claude Code com o backoff dele**, além das 3 tentativas internas do `kiroclient`. Isso já acontece hoje via 502, então não é regressão.
- **Vazamento de dados na mensagem.** Mitigação: só o campo `message`, truncado, com teste.

## Rollout e rollback

- Uma branch, commits pequenos, merge no `main` do fork, rebuild do binário e restart do serviço, como nos commits anteriores.
- Rollback: `git revert` do merge e rebuild. O binário anterior fica salvo como `~/.local/bin/kirocc.<commit>.bak`.

## Premissas e limitações

- A lista de tipos de erro e a política de retry do Claude Code vêm da documentação e do comportamento observado; não há contrato formal.
- Não sei se o Kiro envia `Retry-After`. O campo é preenchido só se existir.
- Se o SSE já começou (keep-alive após 15 s), o status HTTP não muda e o tipo vai no evento `error`.
