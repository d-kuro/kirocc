# Bugfix: respostas vazias do Opus 5.5 viram 502

## Objetivo

Reduzir os turnos em que o Opus 5.5 com raciocínio termina sem texto e sem tool call, e que hoje chegam ao Claude Code como 502. O resultado esperado é menos erros visíveis, menos turnos do Opus gastos e menos tempo parado.

## Critérios de sucesso

- O retry interno do kirocc recupera **70% ou mais** das respostas vazias (hoje recupera 27%).
- Menos de **1%** das requisições do Opus 5.5 com raciocínio terminam em erro por resposta vazia (hoje são 5,4%).
- Nenhuma piora nos modelos que hoje não têm o problema (Sonnet 5, Sonnet 5.5, Haiku 5.5).

## Estado atual (evidência)

Log do serviço em 08/12/2026, 4.335 requisições:

| Medida | Valor |
|---|---|
| Opus 5.5 com raciocínio, primeira tentativa vazia | 163 |
| Retry do kirocc também vazio (502 ao cliente) | 119, ou 73% dos retries |
| Após o 502, o Claude Code reenvia e a 1ª tentativa dele funciona | 96 de 119 (81%) |
| Tempo até a próxima resposta boa | mediana 10 s, p90 37 s |
| Outros modelos com resposta vazia | 0 |

- O retry interno fica em `internal/app/messages/execute.go`, `executeRetry`. Ele roda logo em seguida, sem espera, e zera `ConversationState.ConversationID`. O reenvio do Claude Code acontece depois de um backoff (cerca de 1 s) e mantém o mesmo `conversationId`, porque o kirocc usa o header `X-Claude-Code-Session-Id`.
- O loop de server tools (`internal/app/messages/servertool.go` e `handler.go`) tem uma detecção e um retry próprios.
- A detecção fica em `respconv.responseAccumulator.IsEmptyVisibleEndTurn`: há raciocínio, não há texto, não há tool use e não houve parada local.
- `kiroproto.ParseStream` ignora o `stopReason` do `metadataEvent`, então hoje não dá para saber se o Kiro encerrou por `END_TURN` ou por limite de tokens.
- Os créditos das tentativas descartadas não são registrados: `logAbortedAttemptCredits` nunca aparece no log, porque o Kiro não envia metering nesses casos ou porque ele chega fora da janela.
- Hipótese externa: o Opus 5.5 às vezes escreve a resposta dentro do raciocínio e encerra o turno, também fora do Kiro (issues anthropics/claude-code #104513 e #102807).

## Comportamento atual (bug)

1. WHEN o Opus 5.5 devolve só raciocínio, THE SYSTEM repete a requisição na hora, sem `conversationId`, e a repetição falha em 73% dos casos.
2. WHEN a repetição também volta vazia, THE SYSTEM responde 502 `api_error` "upstream returned empty response", e o Claude Code mostra o erro e reenvia o turno inteiro.

## Comportamento esperado

### Investigação (Fase 0)

- **R1.** THE SYSTEM SHALL ler o `stopReason` do `metadataEvent` e registrá-lo no log `empty visible end_turn detected`.
- **R2.** THE SYSTEM SHALL registrar no log, para cada resposta vazia, o tamanho do raciocínio, se o raciocínio veio como texto (`reasoningContentEvent`) ou por tags, o modelo, o effort e o número da tentativa, sem registrar o conteúdo.
- **R3.** A captura do conteúdo do raciocínio para análise SHALL acontecer só com `-debug` ligado, num arquivo de log temporário autorizado pelo usuário, apagado ao fim da investigação.

### Correção (Fase 1)

- **R4.** THE SYSTEM SHALL oferecer um modo de retry configurável por flag e variável de ambiente, com os valores:
  - `immediate`: o comportamento atual;
  - `delayed`: espera um intervalo configurável antes do retry e mantém o `conversationId`;
  - `nudge`: igual a `delayed`, e acrescenta à mensagem atual uma instrução curta pedindo resposta visível.
- **R5.** O modo padrão SHALL continuar `immediate` até a validação (R9) indicar o melhor modo. Depois disso, o padrão SHALL passar a ser o modo escolhido, com registro do motivo no `tasks.md`.
- **R6.** WHEN o modo é `nudge`, THE SYSTEM SHALL acrescentar a instrução só na segunda tentativa, nunca na primeira, e nunca no histórico enviado em requisições seguintes.
- **R7.** THE SYSTEM SHALL aplicar o mesmo modo de retry no caminho normal (`executeRetry`) e no loop de server tools.
- **R8.** THE SYSTEM SHALL registrar no log, por requisição, o resultado do retry (`recovered` ou `failed`) e o modo usado, para medir os critérios de sucesso.
- **R9.** A escolha do modo padrão SHALL ser feita com pelo menos 30 respostas vazias por modo, comparando a taxa de recuperação.

## Comportamento que não muda (regressão)

- **U1.** Respostas com texto ou com tool use não passam pelo retry.
- **U2.** Paradas locais (`stop_sequence` e `max_tokens`) continuam fora da detecção de resposta vazia.
- **U3.** Se a saída já foi promovida (algum conteúdo já chegou ao cliente), não há retry, como hoje.
- **U4.** Quando o retry também falha, o erro devolvido continua sendo repetível pelo cliente. O Claude Code hoje recupera 81% desses casos no reenvio, e isso não pode piorar.
- **U5.** Os retries de `invalidStateEvent` (`CONTENT_LENGTH_EXCEEDS_THRESHOLD` e outros) continuam zerando o `conversationId`, como hoje.

## Escopo

- Diagnóstico (R1 a R3), modos de retry (R4 a R7) e métricas (R8 e R9).
- Testes unitários e de servidor para cada modo.

## Fora de escopo

- Devolver o raciocínio como texto visível quando o retry falha: ele interromperia o loop do agente, e o reenvio do Claude Code já recupera 81% dos casos.
- Pular o retry interno e deixar só o reenvio do Claude Code: fica como alternativa se nenhum modo atingir os critérios.
- Tradução de outros erros do Kiro (spec `2026-12-08-upstream-error-status-mapping`).

## Dependências e premissas

- A Fase 0 precisa da autorização do usuário para rodar o kirocc em `-debug` durante alguns dias de uso real, porque o log de debug contém os prompts.
- A validação (R9) depende de uso real com Opus 5.5: com a taxa atual (cerca de 5% das requisições do Opus), juntar 30 casos por modo leva por volta de 600 requisições do Opus por modo.
