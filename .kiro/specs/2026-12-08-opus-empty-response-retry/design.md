# Design: retry das respostas vazias do Opus 5.5

Requisitos: `bugfix.md` desta pasta (R1 a R9, U1 a U5), aprovado em 08/12/2026. O usuário autorizou a captura temporária em `-debug` da Fase 0.

## Base consultada

- Código do fork em `main` (`054d7ce`):
  - `internal/app/messages/execute.go`: `executeRetry`, `callAndHandle`, `invocation`.
  - `internal/app/messages/handler.go`: `runServerToolsWithRetry`.
  - `internal/app/messages/response.go`: detecção nos caminhos streaming (~141) e não streaming (~229), `logAbortedAttemptCredits`.
  - `internal/app/messages/servertool.go`: detecção dentro do loop (~279 e ~478).
  - `internal/respconv/accumulator.go`: `IsEmptyVisibleEndTurn`, `ThinkingBuf`, `suppressReasoningContent` (indica raciocínio vindo por tags).
  - `internal/kiroproto/eventstream.go`: `Event`, ramo `EventMetadata` (lê só `tokenUsage`).
  - `internal/config/config.go`: `applyString`, `applyDuration`; `cmd/kirocc/main.go`: `parseFlags`, `buildServer`.
  - `internal/app/messages/service.go`: padrão `With...` para opções do serviço.
- Log do serviço (08/12/2026): números do `bugfix.md`.
- Comportamento externo do Opus 5.5 com resposta dentro do raciocínio: anthropics/claude-code #104513 e #102807.

## Diferenças entre o retry interno e o reenvio do Claude Code

| | Retry do kirocc (`executeRetry`) | Reenvio do Claude Code após 502 |
|---|---|---|
| Espera antes | nenhuma | backoff, começa em ~0,5 a 1 s |
| `conversationId` | zerado | o mesmo (vem do header de sessão) |
| Taxa de recuperação | 27% | 81% na 1ª tentativa |

O loop de server tools (`runServerToolsWithRetry`) já mantém o `conversationId`, porque reconstrói o payload a cada rodada, mas também não espera. Não há dados separados para ele.

## Abordagem escolhida

Fase 0 e Fase 1 são entregues juntas, porque a medição só é útil com os modos disponíveis:

1. **Diagnóstico sempre ligado (R1, R2, R8):** campos novos no log, sem conteúdo.
2. **Modos de retry por flag (R4 a R7):** `immediate` (padrão), `delayed` e `nudge`.
3. **Captura de conteúdo só em debug (R3):** já existe (`upstreamAttemptCapture`, `-debug`); o design só garante que o `stopReason` entra nela.
4. **Validação em uso real (R9):** alternar o modo no serviço e comparar a taxa de `recovered` por modo.

### Alternativas consideradas

| Alternativa | Por que não |
|---|---|
| Mudar direto o padrão para `delayed`, sem flag | Hipótese não confirmada. Sem flag não dá para comparar nem voltar atrás sem rebuild |
| Pular o retry interno (devolver erro na hora) | Fica como plano B (fora de escopo no `bugfix.md`). Faz o erro aparecer em 163 casos em vez de 119 |
| Devolver o raciocínio como texto | Fora de escopo no `bugfix.md`: interrompe o loop do agente |
| Repetir mais de uma vez dentro do kirocc | Aumenta o custo em créditos e o tempo parado sem evidência de ganho. O reenvio do Claude Code já cobre a falha final |

## Interfaces e contratos

### `internal/kiroproto/eventstream.go`

- `Event` ganha `StopReason string`.
- O ramo `EventMetadata` passa a ler também `stopReason` (string, por exemplo `END_TURN`) e preenche `Event.StopReason`.

### `internal/respconv/accumulator.go`

- `responseAccumulator` guarda o último `StopReason` recebido do Kiro em um campo novo `UpstreamStopReason string` (separado de `StopReason`, que hoje significa parada local).
- Novo método `ThinkingFromTags() bool`, que expõe `suppressReasoningContent`.
- `SSEWriter` e `NonStreamingAccumulator` expõem os dois valores, no mesmo padrão de `ThinkingLen()`.

### Configuração (`internal/config/config.go`, `cmd/kirocc/main.go`)

| Flag | Variável | Padrão | Valores |
|---|---|---|---|
| `-empty-retry-mode` | `KIROCC_EMPTY_RETRY_MODE` | `immediate` | `immediate`, `delayed`, `nudge` |
| `-empty-retry-delay` | `KIROCC_EMPTY_RETRY_DELAY` | `1s` | duração de 0 a 10 s |

- Valor inválido falha na inicialização com mensagem clara, como as outras opções.
- `buildServer` repassa para `messages.Service` com `WithEmptyRetry(mode, delay)`.

### `internal/app/messages`

- Novo tipo `emptyRetryPolicy` com `mode` e `delay`, guardado no `Service`.
- `executeRetry`:
  - Se o motivo for `retryReasonEmptyVisibleEndTurn`:
    - `immediate`: zera o `conversationId` e repete na hora (igual a hoje).
    - `delayed`: espera `delay` (respeitando `ctx`) e repete mantendo o `conversationId`.
    - `nudge`: igual a `delayed`, e antes de repetir acrescenta a instrução ao `inv.payload.ConversationState.CurrentMessage.UserInputMessage.Content`.
  - Se o motivo for um `invalidStateEvent` repetível: zera o `conversationId` e repete na hora, sem mudança (U5).
- `runServerToolsWithRetry`: aplica a mesma espera e a mesma instrução. Como o orquestrador reconstrói o payload a cada `run`, a instrução entra por um campo novo do orquestrador (`retryNudge string`), usado só na primeira rodada da segunda execução.
- A instrução fica numa constante, em inglês como o restante dos prompts internos:

  ```text
  <system-reminder>Your previous reply to this message ended without any visible text or tool call. Reply now: write your answer to the user as text, or call the next tool.</system-reminder>
  ```

- A instrução só entra no payload enviado ao Kiro. Ela não volta para o cliente e não entra no histórico das próximas requisições, porque o histórico é reconstruído a partir das mensagens do cliente (R6).
- Ela entra no fim da mensagem atual, então não quebra o cache do início do prompt.

### Logs

- `empty visible end_turn detected` ganha `upstream_stop_reason`, `thinking_from_tags`, `model`, `effort`, `attempt` e `retry_mode` (R1, R2).
- Novo log `empty response retry outcome`, com `outcome` (`recovered` ou `failed`), `retry_mode`, `delay` e `model`, emitido uma vez por requisição que teve resposta vazia na primeira tentativa (R8). Vale para o caminho normal e para o de server tools.

## Arquivos e símbolos afetados

| Arquivo | Mudança |
|---|---|
| `internal/kiroproto/eventstream.go` | `Event.StopReason`, leitura do `stopReason` |
| `internal/respconv/accumulator.go`, `streaming.go`, `nonstreaming.go` | `UpstreamStopReason`, `ThinkingFromTags()` e os getters |
| `internal/config/config.go` | campos, padrões, variáveis de ambiente e validação |
| `cmd/kirocc/main.go` | flags e `buildServer` |
| `internal/server/server.go` | repassar a opção |
| `internal/app/messages/service.go` | `WithEmptyRetry`, `emptyRetryPolicy` |
| `internal/app/messages/execute.go` | `executeRetry` por modo e por motivo |
| `internal/app/messages/handler.go`, `servertool.go` | retry do loop de server tools |
| `internal/app/messages/response.go` | campos novos no log |
| `README.md` | flags novas |
| testes nos mesmos pacotes | casos novos |

## Testes

- `kiroproto`: frame `metadataEvent` com `stopReason`; o campo chega no `Event`.
- `config`: padrões, variáveis de ambiente e valores inválidos.
- `messages` com cliente falso que devolve vazio e depois texto, para cada modo:
  - `immediate`: segundo payload sem `conversationId`, sem espera, sem instrução.
  - `delayed`: segundo payload com o mesmo `conversationId`, chamado depois do `delay`, sem instrução.
  - `nudge`: segundo payload com o mesmo `conversationId` e com a instrução no fim do `content`; o primeiro payload sem a instrução.
  - Em todos: log `outcome=recovered`. Com vazio duas vezes: `outcome=failed` e erro 502 repetível (U4).
- `messages`: `invalidStateEvent` repetível continua zerando o `conversationId` em qualquer modo (U5).
- Servidor de server tools: mesmos três casos via `runServerToolsWithRetry`.
- Cancelamento: `ctx` cancelado durante a espera encerra sem segunda chamada.
- Regressão: suíte atual inteira, inclusive os testes atuais de resposta vazia.

## Validação em uso real (R9)

1. Fazer deploy com o padrão `immediate` e os logs novos. Coletar a linha de base.
2. Trocar para `delayed` via `KIROCC_EMPTY_RETRY_MODE` no `~/.config/kirocc/env` e reiniciar. Coletar 30 ou mais casos.
3. Repetir com `nudge`.
4. Calcular a taxa de `recovered` por modo a partir do journal. Escolher o modo com a maior taxa, desde que fique em 70% ou mais. Mudar o padrão no código e registrar os números no `tasks.md`.
5. Se nenhum modo chegar a 70%, registrar e abrir decisão sobre o plano B (pular o retry interno).

Paralelamente, durante a Fase 0, rodar uma segunda instância em `-debug` só quando o usuário quiser capturar conteúdo, com o log em `/tmp` e apagado ao final (R3).

## Riscos

- **A espera aumenta o tempo** só nos casos vazios: cerca de 1 s em 5% das requisições do Opus.
- **A instrução pode mudar o comportamento do modelo** na segunda tentativa, por exemplo forçando texto quando o certo seria chamar uma tool. Por isso o texto pede "texto ou a próxima tool", e o modo `nudge` só vira padrão se os números mostrarem ganho.
- **Manter o `conversationId` pode repetir um estado ruim no servidor do Kiro.** O motivo de zerar hoje (estado preso) vale para `invalidStateEvent`, que continua zerando.
- **Validação lenta:** juntar 30 casos por modo leva dias de uso.

## Rollout e rollback

- Merge com padrão `immediate`: nenhuma mudança de comportamento até trocar a variável.
- Trocar de modo não precisa de rebuild, só de restart do serviço.
- Rollback total: `git revert` do merge e rebuild.

## Premissas e limitações

- A causa exata das respostas vazias não é conhecida. O design mede e compara em vez de supor.
- O comportamento do Kiro com o `conversationId` repetido não está documentado.
- Os créditos das tentativas descartadas continuam sem registro, porque o Kiro não informa o consumo delas.
