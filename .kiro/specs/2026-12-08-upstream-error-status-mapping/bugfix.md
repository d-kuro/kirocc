# Bugfix: erros do Kiro chegam ao Claude Code como 502

## Objetivo

Fazer o kirocc devolver ao cliente o status HTTP e o tipo de erro da API Anthropic que correspondem ao erro que o Kiro retornou, para que o Claude Code pare de repetir requisições que nunca vão funcionar (por exemplo, modelo inválido) e mostre uma mensagem útil.

## Critérios de sucesso

- Uma requisição com modelo não liberado (`INVALID_MODEL_ID`) recebe **400** com uma mensagem que nomeia o modelo, e o Claude Code mostra o erro sem repetir a requisição.
- Nenhum erro de validação, autenticação ou permissão do Kiro chega ao cliente como 502.
- Erros transitórios (429 e 5xx) continuam sendo repetíveis pelo cliente.

## Estado atual (evidência)

- Os três pontos que chamam `GenerateAssistantResponse` e respondem ao cliente tratam qualquer erro do Kiro como **502 `api_error` "upstream API error"**:
  - `internal/app/messages/execute.go`, `callAndHandle`
  - `internal/app/messages/servertool.go`, caminho streaming (linha ~152) e não streaming (linha ~427)
- `internal/app/messages/advisor.go` também chama o Kiro, mas transforma a falha em um resultado de tool (`AdvisorErrorUnavailable`), não em resposta HTTP.
- O erro do Kiro já chega estruturado em `kiroclient.UpstreamError` (`Status`, `Exception`, `Body`), mas a informação só vai para o log (`logUpstreamError`).
- No log do serviço em 08/12/2026: 115 respostas `INVALID_MODEL_ID`, vindas de só 3 sessões, com 33 a 44 repetições cada. Os intervalos entre as repetições (1,1 s, 1,6 s, 2,5 s, 5,2 s, 10 s, 17 s, 33 s) são o backoff do Claude Code repetindo cada 502 por cerca de 2 minutos. Também houve 8 respostas 429 `ThrottlingException`, que viraram 502.

## Comportamento atual (bug)

1. WHEN o Kiro responde 400 `ValidationException` com `reason` `INVALID_MODEL_ID`, THE SYSTEM responde 502 `api_error` "upstream API error".
2. WHEN o Kiro responde qualquer outro 4xx, THE SYSTEM responde 502.
3. WHEN o Kiro responde 429 `ThrottlingException`, THE SYSTEM responde 502, sem indicar que é limite de requisições.

## Comportamento esperado

- **R1.** WHEN o Kiro responde 400 com `reason` `INVALID_MODEL_ID`, THE SYSTEM SHALL responder **400** com tipo `invalid_request_error` e uma mensagem que inclua o ID do modelo pedido pelo cliente e diga que ele não está disponível na conta ou organização Kiro.
  - Aceite: teste de servidor com cliente falso que devolve esse erro; o corpo JSON tem `status 400`, `error.type == "invalid_request_error"` e a mensagem contém o modelo pedido.
- **R2.** WHEN o Kiro responde 400 `ValidationException` com outro `reason`, THE SYSTEM SHALL responder 400 `invalid_request_error` com a mensagem do Kiro (`message` do corpo AWS), ou uma mensagem genérica se o corpo não puder ser lido.
- **R3.** WHEN o Kiro responde 429, THE SYSTEM SHALL responder **429** com tipo `rate_limit_error` e, se o Kiro enviar `Retry-After`, repassar esse header.
- **R4.** WHEN o Kiro responde 401, THE SYSTEM SHALL responder 401 `authentication_error`; WHEN responde 403, THE SYSTEM SHALL responder 403 `permission_error`.
- **R5.** WHEN o Kiro responde 5xx, 408 ou 409, um status fora da faixa 4xx (por exemplo, 200 com envelope de exceção AWS), ou a falha é de rede ou timeout, THE SYSTEM SHALL continuar respondendo 502 `api_error`, que o cliente repete.
- **R6.** WHEN o erro acontece depois de a resposta SSE já ter começado (headers enviados por keep-alive), THE SYSTEM SHALL enviar o evento SSE `error` com o mesmo `type` da tabela acima, já que o status HTTP não pode mais mudar.
- **R7.** THE SYSTEM SHALL aplicar a mesma tradução nos três pontos de chamada que respondem ao cliente, listados no estado atual.
- **R8.** THE SYSTEM SHALL nunca incluir na mensagem enviada ao cliente o token de autenticação, o profile ARN ou o corpo bruto completo do Kiro; só o campo `message` e o `reason`.

## Comportamento que não muda (regressão)

- **U1.** As retentativas internas do `kiroclient` (403 com refresh de token, 429 e 5xx) continuam como estão; a tradução só se aplica ao erro final.
- **U2.** Os erros de `invalidStateEvent` (`classifyUpstreamError`), inclusive os que geram retry, continuam como estão.
- **U3.** O log `kiro api error` continua com os mesmos campos.
- **U4.** Requisições bem-sucedidas não mudam.

## Escopo

- Tradução de erros HTTP do Kiro nos três pontos de chamada que respondem ao cliente.
- Testes unitários da tradução e testes de servidor (streaming e não streaming).

## Fora de escopo

- Esconder do `/v1/models` os modelos bloqueados pela organização.
- Mudar a política de retentativas do `kiroclient`.
- O advisor (`advisor.go`), que já devolve a falha como resultado de tool.
- Respostas vazias do Opus 5.5 (spec separada: `2026-12-08-opus-empty-response-retry`).
