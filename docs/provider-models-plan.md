# Correctif providers / modèles / OpenCode

## Problème

Une définition de provider instance peut être Effective dans le contexte d’une session, mais `StartAgentSession` ne lui transmet que l’ancien `user_secret.provider`. L’entrypoint du pod ne crée qu’un `cli.json` vide. La console ne permet pas de distinguer les modèles disponibles, activés et le modèle par défaut.

## Contrat retenu

- La branche corrective part de `m3-audit` (`a9e18fa`) et ajoute une migration `0015_provider_models`, postérieure à `0014_audit`; `m3-audit` et son commit restent intacts.
- Conserver les scopes `instance → workspace → project → user`, les presets, les overrides chiffrés et leurs règles d’héritage. Les vues effectives restent assainies : jamais de blob chiffré ni de clé en clair dans une réponse API ou l’UI.
- `model_provider.is_default` reste le default du **provider**. Ajouter seulement `model_provider.models` (`jsonb`, tableau d’entrées `{id, enabled, is_default}`), avec `CHECK (jsonb_typeof(models) = 'array')`. Il n’y a pas de colonne `default_model` ni de champ `owned_by` : le default du modèle est dérivé des entrées. Les lignes existantes ont `models=[]`.
- Le catalogue est géré manuellement par IDs, sans découverte réseau ni nouvelle surface SSRF. Sur le wire, `id`, `enabled` et `is_default` sont requis et les champs inconnus sont rejetés. Au plus 512 entrées; chaque ID fait 1 à 256 octets UTF-8 après trim, ne contient aucun caractère de contrôle ni `#`, et les doublons après trim sont rejetés (la casse reste significative). L’ordre du tableau est conservé pour le fallback du default. Les `/` sont autorisés, car ils sont valides dans un modèle upstream. Le décodeur JSON partagé exige un seul document : une seconde valeur ou du texte après le corps valide est rejeté (422), y compris sur les autres endpoints.
- Normalisation déterministe : trim des IDs; un `is_default:true` sur une entrée désactivée est simplement effacé (il ne force pas l’entrée à être activée); plusieurs defaults **activés** explicites sont rejetés (422); si aucun default activé n’est explicite, le premier modèle activé devient default; si tous sont désactivés, tous les flags default sont effacés. Un catalogue vide ou non vide tous désactivés est valide en administration et n’a aucun `default_model`; il ne produit ni `model` ni `small_model` racine. En revanche, un provider default sans aucun modèle activé fait échouer explicitement `StartAgentSession` — y compris `models=[]` après migration — au lieu de déposer un pod sans modèle ou de retomber sur une ancienne clé. L’UI affiche cet avertissement. La construction de configuration re-dérive et valide défensivement le catalogue avant de l’émettre.
- Les modèles sont gérés uniquement sur la définition locale administrable. Une définition héritée reste en lecture seule, comme son endpoint; un override personnel ne change que la clé, pas le catalogue de modèles.
- L’endpoint d’administration est `PUT /model-providers/{id}/models`, avec `providerAccess` pour les permissions. La réponse contient le provider assaini, ses modèles et le `default_model` dérivé, jamais la clé.
- `StartAgentSession` résout le provider default effectif dans le contexte `{user, project, workspace}` avec une requête ciblée (un provider et ses overrides seulement), puis déchiffre uniquement sa clé effective (own/inherited/override/`cleared`). La sélection du winning override partage le même helper que la vue effective. La requête ciblée reproduit aussi exactement la visibilité et l’élection du default le plus proche (`user > project > workspace > instance`) de `ListEffectiveModelProviders`; un test de parité compare les deux chemins sur des fixtures à defaults multiples. En cas de blob illisible, le démarrage échoue explicitement, sans repli.
- Précedence des credentials : si un provider default est résolu, `user_secret.provider` n’est **pas lu** et sa clé legacy n’est pas injectée; seul le provider et sa clé effective sont utilisés, même si cette clé est absente. Si aucun provider default n’existe, le comportement legacy `user_secret.provider` est conservé et aucune configuration OpenCode n’est générée. Le correctif remplace donc explicitement la restriction MVP de `docs/m2-plan.md` qui différée l’injection des clés partagées.
- Une clé effective absente (définition keyless ou override `cleared`) est une configuration valide : omettre `settings.apiKey` et l’entrée `env` correspondante dans OpenCode. Ne jamais référencer une variable vide comme credential.
- La configuration OpenCode est sérialisée dans `SessionRequest.OpenCodeConfig` et transmise comme variable d’environnement `PACWAI_OPENCODE_CONFIG`. L’entrypoint l’écrit atomiquement (temp + `mv`) dans `/workspace/.config/opencode/opencode.json`, en écrasant une version altérée, et exporte aussi `OPENCODE_CONFIG_CONTENT` avec le même JSON. Le contenu inline est prioritaire sur le `opencode.json` du dépôt dans OpenCode 2.6.6 (essai local confirmé); le fichier global reste présent pour les autres clients. Sans cette variable, le fichier existant n’est pas touché. Le JSON ne contient jamais la clé en clair.
- Pour que la liste PacWai soit réellement restrictive, le provider OpenCode est nommé `pacwai-<slug>`, jamais le slug intégré (`anthropic`, `openai`, etc.). Le package est `@opencode/ai/providers/anthropic`, `@opencode/ai/providers/openai` ou `@opencode/ai/providers/openai-compatible` selon `provider_type`; `other` utilise explicitement le package compatible. Les modèles sont dans `providers.<pacwai-slug>.models.<id>`, avec `modelID` égal à l’ID upstream et `disabled:true` pour les entrées désactivées. `model` et `small_model` pointent sur `pacwai-<slug>/<default_model>` uniquement lorsqu’un default activé existe. Ainsi les slugs intégrés ne laissent pas leur catalogue complet sélectionnable.
- Modèle de confiance à documenter : une clé instance/workspace/project est lisible par l’utilisateur de session dans le pod (environnent et processus du même UID); un override personnel est la mitigation utilisateur et `SessionEgressCIDRs` borne l’exfiltration. La configuration inline empêche le dépôt de modifier la configuration active, mais ne remplace pas un futur proxy/secret resource ou une quantification plus stricte des clés. Le gateway doit être accessible depuis le pod : son CIDR/host doit figurer dans `PACWAI_K8S_SESSION_EGRESS_CIDRS` (et les politiques de run si nécessaire).
- La migration down de `0015` refuse de supprimer un catalogue non vide ; elle ne peut donc pas effacer silencieusement la configuration des modèles. Les changements de provider, de clé ou de modèles sont pris en compte au prochain `StartAgentSession`; un restart de session est nécessaire.

## Vérifications OpenCode 2.6.6

Le binaire `@opencode/cli@2.6.6` a été exécuté localement avec des configurations isolées:

- un provider custom avec `models` n’expose que les entrées activées et `disabled:true` retire l’entrée de la sélection;
- un catalogue custom vide ne produit aucun modèle custom sélectionnable;
- un provider dont le slug est `openai` conserve son catalogue intégré, d’où le préfixe `pacwai-`;
- `OPENCODE_CONFIG_CONTENT` override la configuration du dépôt de test;
- le schéma officiel confirme `providers.<id>`, `package`, `env`, `settings.baseURL`, `settings.apiKey`, `models.<id>`, `modelID`, `disabled`, et la racine `model` au format `provider/model` ;
- un ID de modèle contenant `/` fonctionne dans la référence racine (`pacwai-openrouter/meta-llama/llama-3` est résolu en provider `pacwai-openrouter` et modèle `meta-llama/llama-3`) avec OpenCode 2.6.6.

## Test Design

- Migration : colonne, default, constraint de tableau, conservation des providers existants, down migration sans toucher `0014_audit` et refus de tout downgrade qui supprimerait un catalogue non vide.
- Domaine : validation/normalisation des modèles et bornes, unicité du default, enable/disable, ajout manuel, isolation des scopes, persistance Get/List/Effective, et résolution de la clé effective (own/inherited/override/cleared). Ajouter un test de parité entre la résolution ciblée et `IsEffectiveDefault` de `ListEffectiveModelProviders` pour chaque combinaison de scopes. Tester le fallback legacy uniquement sans provider default, l’absence de repli pour un catalogue vide ou tout désactivé, l’absence de lecture de `user_secret.provider` quand un provider est résolu, et l’échec sur déchiffrement.
- OpenCode : provider `pacwai-<slug>`, packages dont `other`, `modelID`, disabled, defaults racine, catalogue vide/all-disabled rejeté, clé absente omise, placeholder `{env:PACWAI_PROVIDER_TOKEN}` conservé seulement avec une clé, aucune fuite de secret.
- API : permissions du endpoint models et réponses assainies; aucune clé en clair dans aucune réponse (création, rotation, override, listes, GET, PATCH, models ou effective); champs inconnus et defaults multiples rejetés.
- Runner : `PACWAI_OPENCODE_CONFIG` présent seulement avec une configuration, aucune clé en clair dans le JSON, pod hardening inchangé.
- Entrypoint : les tests Go de `deploy/images/pacwai-session-real` exécutent le bloc réel sous `sh` avec un workspace temporaire et vérifient l’écriture atomique du bon fichier, le remplacement d’un fichier altéré, `OPENCODE_CONFIG_CONTENT` exporté, le placeholder conservé, l’absence de fuite de secret et le comportement sans provider. Un smoke test optionnel peut utiliser le binaire 2.6.6 sans réseau.
- Web : types/clients, normalisation et interactions du gestionnaire de modèles dans le composant partagé, disponibles sur Instance, Workspace, Project et Profile; avertissement si aucun modèle activé et note que le secret legacy personnel est inutilisé tant qu’un provider default est résolu.
- Validation complète avec la base jetable `pacwai_m3_test` uniquement; ne jamais utiliser la base applicative `pacwai`.

## Découpage proposé

1. Migration + types/modèles + validation et persistance des modèles + tests RED.
2. Résolution effective de la clé et construction/test de la configuration OpenCode + tests RED.
3. API models et sécurisation des permissions + tests RED.
4. Runner + entrypoint + tests d’injection.
5. API web + composant `ProvidersSection` + branchement des quatre pages + tests.
6. Documentation (`docs/m2-plan.md` inclus), validation finale, revue `@check`/`@simplify`.
