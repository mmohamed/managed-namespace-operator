# Live test suite

Suite de tests **de bout en bout** qui déploie réellement l'opérateur sur un
cluster Kubernetes accessible (par défaut le contexte kubectl courant, par
exemple `docker-desktop`) et vérifie tous les comportements observables en
production. Contrairement aux tests unitaires (envtest), cette suite valide la
chaîne complète : admission webhook (+ certificats cert-manager), RBAC réel,
réconciliation, callbacks HTTP réels, métriques et garbage collection.

## Arborescence

```
test/live/
├── README.md                  ← ce fichier
├── run-tests.sh               ← lanceur automatisé (32 assertions)
├── fixtures/                  ← YAML de test (un fichier par scénario)
│   ├── callback-sink.yaml     ← serveur HTTP de test (compteur/flaky/timeout)
│   ├── metrics-reader-binding.yaml
│   ├── mn-basic.yaml
│   ├── mnc-basic.yaml         ← RoleBinding + ConfigMap (__TARGET__) + ClusterRole + callback
│   ├── mnc-invalid-yaml.yaml  ← rejeté par le webhook
│   ├── mnc-invalid-pss.yaml   ← rejeté par le webhook
│   ├── mnc-invalid-uri.yaml   ← rejeté par le webhook
│   ├── mnc-pss-conflict.yaml  ← test strictest-wins
│   ├── mnc-propagation.yaml   ← propagation MNC → MN existant
│   ├── mnc-suspended.yaml     ← configuration suspendue ignorée
│   ├── mnc-callback-only-once.yaml
│   ├── mnc-callback-flaky.yaml
│   ├── mnc-callback-fail.yaml
│   ├── mnc-callback-timeout.yaml
│   ├── mnc-unmanaged.yaml + unmanaged-clusterrole.yaml
│   └── sink/                  ← source du serveur de test (main.go, Dockerfile)
```

## Prérequis

1. Un cluster joignable (`kubectl config current-context` — ex. `docker-desktop`).
   > ⚠️ La suite crée/supprime des ressources **cluster-scoped** (ManagedNamespace,
   > ClusterRoleBindings…). Utilisez un cluster de test dédié, pas un cluster de production.
2. L'opérateur déployé :
   ```sh
   docker build -t medinvention/managed-namespace:dev .
   make deploy IMG=medinvention/managed-namespace:dev
   ```
3. cert-manager installé (**optionnel** — l'opérateur fonctionne sans : en
   l'absence de `--webhook-cert-path`, il génère sa propre CA auto-signée et
   injecte le `caBundle` de son ValidatingWebhookConfiguration. Le scaffold
   `config/default` (kustomize) l'exige pour le certificat du webhook) :
   ```sh
   kubectl apply -f https://github.com/cert-manager/cert-manager/releases/download/v1.20.0/cert-manager.yaml
   kubectl wait --for=condition=Available deployment --all -n cert-manager --timeout=240s
   ```
4. Docker (pour rebuilder l'image du `callback-sink` ; optionnel si l'image
   `mn-callback-sink:live` existe déjà).

## Exécution

```sh
./test/live/run-tests.sh                      # contexte kubectl courant
KUBE_CONTEXT=docker-desktop ./test/live/run-tests.sh
# ou:
make test-live
```

Le lanceur est **idempotent** : il nettoie l'état résiduel entre les phases
(`delete_all_mns`) et rebuilde l'image du sink si docker est disponible.
Code de sortie non nul si un scénario échoue ; récapitulatif PASS/FAIL en fin
de run.

## Scénarios couverts

| Phase | Scénarios vérifiés |
|---|---|
| 1 | Serveur de callbacks + client curl déployés |
| 2 | **Webhook d'admission** : rejet du YAML invalide, du niveau PSS invalide, du schéma d'URI non-HTTP ; acceptation d'une config valide |
| 3 | **Cycle de vie** : MN → Available ; Namespace créé avec annotations/labels propagés ; finalizer ; **PSS strictest-wins** ; RoleBinding/ClusterRole/ConfigMap managés ; substitution `__TARGET__` ; ownerReferences ; config `suspended` ignorée |
| 4 | **Propagation** : un MNC créé *après* le MN se propage aux namespaces existants (vérifie le `Watches` MNC→MN) |
| 5 | **Callbacks** : `onlyOnChange` (1 appel, stable après re-réconciliations) ; retries sur endpoint instable ; échec → condition `Degraded` ; **récupération** → `Available` + `Degraded` purgée ; timeout client respecté |
| 6 | **Ressource non gérée** : un ClusterRole étrange (sans annotations de gestion) décluche `Degraded` au lieu d'être adopté |
| 7 | **Suppression** : finalizer → Namespace supprimé ; ressources managées GC via ownerReferences |
| 8 | **Métriques** : `managednamespace_reconcile_total`, `managednamespace_callbacks_total` exposées (port-forward + token SA) |

## Comportements observés pendant les tests live (à connaître)

1. **Prévention d'escalade RBAC** : le SA du manager ne peut pas *créer* un
   RoleBinding/ClusterRole accordant des permissions qu'il ne détient pas.
   Les fixtures utilisent donc des rôles que le SA détient
   (`managed-namespace-manager-role`, règles sur `configmaps`). En production,
   voir [docs/least-privilege-rbac.yaml](../../docs/least-privilege-rbac.yaml).
2. **Ordre de liste non déterministe** : le cache informer ne garantit pas
   l'ordre du `List` des MNC. L'opérateur trie désormais par nom
   (`slices.SortStableFunc`) pour un ordre d'application déterministe.
3. **Backoff exponentiel** : un callback en échec permanent provoque un
   backoff exponentiel (comportement standard controller-runtime). La
   suppression de la cause (le MNC fautif) rétablit la réconciliation — la
   phase 5c vérifie cette récupération.
4. **Sémantique des callbacks** : sans `onlyOnChange`, un callback est
   exécuté à **chaque réconciliation** (y compris les réconciliations
   déclenchées par les événements sur le Namespace possédé). C'est le
   comportement documenté ; `onlyOnChange: true` ne déclenche le callback
   qu'au changement de définition.

## Nettoyage

```sh
kubectl delete mn --all 2>/dev/null
kubectl delete pod -n managed-namespace-system mn-sink-client --ignore-not-found
make undeploy                      # retire l'opérateur
helm uninstall managed-namespace -n managed-namespace-system  # si chart helm
kubectl delete -f https://github.com/cert-manager/cert-manager/releases/download/v1.20.0/cert-manager.yaml  # si besoin
```
