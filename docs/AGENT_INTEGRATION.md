# Intégrer Tritunnel dans la boucle agentique

Brief à donner à l'agent qui travaille sur le code de la boucle agentique.
But : que les modèles de la boucle puissent publier les sites qu'ils lancent
dans leur conteneur, à une URL publique `https://<nom>.tunnel.tritounet.fr`.

## Contexte (déjà en place, ne rien refaire)

- La passerelle Tritunnel tourne sur le VPS (service compose Dokploy, derrière
  Traefik, certificat wildcard OK). Santé : `https://tunnel.tritounet.fr/health`
  répond `{"status":"ok"}`.
- La boucle agentique tourne dans un conteneur Docker sur ce même VPS. Les
  sites créés par les modèles sont des processus dans ce même conteneur
  (ex. `npm run dev` sur le port 5173, `python3 -m http.server 3000`).
- Il reste à faire, **dans le dépôt de la boucle agentique** :
  1. mettre le binaire `tritunnel` dans l'image du conteneur ;
  2. lui donner l'adresse de la passerelle et le token ;
  3. déclarer son serveur MCP auprès de la boucle.

Code source du client : https://github.com/Tritounet1/tritunnel (branche `main`).

## 1. Binaire dans l'image

Le binaire est publié dans l'image `ghcr.io/tritounet1/tritunnel` (publique,
reconstruite à chaque push sur `main`, linux/amd64 et linux/arm64). Il est
statique (Go, `CGO_ENABLED=0`) : il marche dans n'importe quelle image Linux
(Debian, Alpine, Ubuntu…). Une ligne suffit dans le Dockerfile de la boucle :

```dockerfile
COPY --from=ghcr.io/tritounet1/tritunnel:latest /usr/local/bin/tritunnel /usr/local/bin/tritunnel
```

Pour figer une version, remplacer `latest` par un tag `sha-<commit>` (liste
des tags : https://github.com/Tritounet1/tritunnel/pkgs/container/tritunnel).
Si un build multi-stage depuis les sources est déjà en place, il marche
toujours, mais n'est plus nécessaire.

Vérification après build : `docker run --rm <image> tritunnel version`
(0.4.0 ou plus).

## 2. Configuration (variables d'environnement)

À définir sur le conteneur de la boucle (onglet Environment du service dans
Dokploy) — **ne jamais commiter le token** :

```
TRITUNNEL_SERVER=https://tunnel.tritounet.fr
TRITUNNEL_TOKEN=<token fourni par l'utilisateur, identique à TRITUNNEL_TOKENS de la passerelle>
```

`TRITUNNEL_SERVER` accepte `https://…` ou `wss://…` (le client ajoute
`/api/v1/connect` lui-même).

Test manuel dans le conteneur :

```bash
python3 -m http.server 3000 &          # ou n'importe quel serveur web
tritunnel http -s test 3000            # affiche : Forwarding https://test.tunnel.tritounet.fr -> http://localhost:3000
curl https://test.tunnel.tritounet.fr  # depuis n'importe où
```

`Ctrl+C` ferme le tunnel. Un token faux donne une erreur
immédiate (`the gateway refused the agent token`).

## 3. Serveur MCP

`tritunnel mcp` est un serveur MCP qui expose trois outils :

| Outil | Entrée | Sortie |
|---|---|---|
| `expose_port` | `port` (requis), `subdomain` (optionnel, aléatoire sinon), `host` (optionnel, défaut `localhost`), `password` (optionnel, 8 à 128 caractères) | `url`, `subdomain`, `target`, `listening` (un serveur répond-il déjà sur le port), `protected`, `note` |
| `list_tunnels` | — | `tunnels` : liste avec `url`, `subdomain`, `target`, `online`, `protected`, `last_activity` |
| `close_tunnel` | `subdomain` | `closed` |

Comportement utile à connaître :
- `expose_port` rappelé avec le même sous-domaine et le même port renvoie
  l'URL existante (idempotent) ; même sous-domaine sur un autre port → erreur
  `subdomain_taken`. Avec un autre mot de passe, le tunnel est recréé avec le
  nouveau (même URL).
- Avec `password`, la passerelle demande une authentification HTTP Basic :
  n'importe quel nom d'utilisateur, et ce mot de passe. Le site ne voit jamais
  l'en-tête `Authorization`.
- Un tunnel ouvert par MCP se ferme seul après **24 h sans visite**
  (`--idle-timeout` ou `TRITUNNEL_IDLE_TIMEOUT`, ex. `2h` ; `0` = jamais). Une
  visite = des données envoyées par un visiteur (requête, message WebSocket).
- Si la connexion à la passerelle tombe, le client se reconnecte seul (backoff
  1 s → 30 s) et recrée les tunnels **sous les mêmes sous-domaines**.
- Les tunnels vivent **tant que le processus `tritunnel mcp` vit**.
- Le site reçoit `Host: localhost:<port>` : pas besoin de régler
  `allowedHosts` de Vite. WebSockets et hot reload passent.
- Sous-domaine : minuscules, chiffres, tirets internes, 63 caractères max.

### Mode A — stdio (le plus simple)

La boucle lance `tritunnel mcp` comme sous-processus. Les variables
`TRITUNNEL_SERVER` / `TRITUNNEL_TOKEN` doivent arriver dans l'environnement du
sous-processus (les passer explicitement si le client MCP filtre l'env).

Format `mcpServers` (Claude Code, Claude Agent SDK, Claude Desktop…) :

```json
{
  "mcpServers": {
    "tritunnel": {
      "command": "tritunnel",
      "args": ["mcp"],
      "env": {
        "TRITUNNEL_SERVER": "https://tunnel.tritounet.fr",
        "TRITUNNEL_TOKEN": "${TRITUNNEL_TOKEN}"
      }
    }
  }
}
```

Limite : si la boucle démarre un processus MCP par session/conversation, les
tunnels se ferment à la fin de la session. Si les sites doivent rester en
ligne après, utiliser le mode B.

### Mode B — HTTP (processus durable, partagé)

Lancer un seul processus long au démarrage du conteneur (entrypoint,
supervisord, s6…) :

```bash
tritunnel mcp --listen 127.0.0.1:7070 --mcp-token "$TRITUNNEL_MCP_TOKEN"
```

(ou variables `TRITUNNEL_MCP_LISTEN` / `TRITUNNEL_MCP_TOKEN`). Endpoint MCP
« streamable HTTP » : `http://127.0.0.1:7070/mcp`, avec l'en-tête
`Authorization: Bearer <TRITUNNEL_MCP_TOKEN>` (sans token → 401). Écouter sur
`127.0.0.1` suffit puisque la boucle est dans le même conteneur.

```json
{
  "mcpServers": {
    "tritunnel": {
      "type": "http",
      "url": "http://127.0.0.1:7070/mcp",
      "headers": { "Authorization": "Bearer ${TRITUNNEL_MCP_TOKEN}" }
    }
  }
}
```

Les tunnels survivent alors aux sessions de la boucle ; `list_tunnels` montre
ceux encore ouverts.

## 4. Consigne à ajouter au prompt système des modèles (suggestion)

> Pour montrer un site web que tu as lancé : démarre d'abord le serveur
> (en arrière-plan, écoutant sur localhost ou 0.0.0.0), puis appelle
> `expose_port` avec son port et un sous-domaine court et parlant. Donne
> l'URL renvoyée à l'utilisateur. Si `listening` est faux, le serveur n'est
> pas encore prêt : vérifie qu'il tourne. Si le site ne doit pas être
> public, passe un `password` (8 caractères minimum) et donne-le à
> l'utilisateur avec l'URL. Ferme le tunnel avec `close_tunnel` quand le site
> n'est plus utile.

## 5. Critères de fin

- [ ] `tritunnel version` marche dans le conteneur de la boucle.
- [ ] `tritunnel http -s test 3000` publie un serveur de test sur
      `https://test.tunnel.tritounet.fr`.
- [ ] Depuis la boucle, un modèle liste les trois outils `tritunnel`.
- [ ] Un modèle lance un site puis `expose_port` → l'URL s'ouvre dans un
      navigateur, avec un certificat valide.
- [ ] Le token n'apparaît dans aucun fichier commité.

## Dépannage

| Symptôme | Cause probable |
|---|---|
| `the gateway refused the agent token` | `TRITUNNEL_TOKEN` absent ou différent de `TRITUNNEL_TOKENS` côté passerelle |
| Page 404 « Tunnel not found » | aucun tunnel ouvert sous ce nom (processus MCP terminé ? fermé après 24 h sans visite ?) |
| Page 401 « Password required » | tunnel protégé : entrer n'importe quel nom et le mot de passe passé à `expose_port` |
| Page 502 « Local service unreachable » | le site ne répond pas sur le port indiqué dans le conteneur |
| `subdomain_taken` | nom déjà utilisé par un autre tunnel ; en choisir un autre ou fermer l'ancien |
| Les outils MCP n'apparaissent pas (stdio) | rien ne doit écrire sur stdout à part le protocole ; le binaire n'est pas dans le `PATH` |
