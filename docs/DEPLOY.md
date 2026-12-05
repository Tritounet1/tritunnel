# Déployer Tritunnel sur Dokploy avec un domaine OVH

Objectif : `https://<nom>.tunnel.tritounet.fr` pour chaque site, et
`https://tunnel.tritounet.fr` comme point de connexion des agents.
Cette configuration se fait une seule fois ; ensuite, aucun réglage par site.

## 1. DNS chez OVH

Dans la zone `tritounet.fr`, créer deux enregistrements vers l'IP publique du VPS :

| Sous-domaine | Type | Cible |
| --- | --- | --- |
| `tunnel` | A | IP du VPS |
| `*.tunnel` | A | IP du VPS |

Ajouter les équivalents AAAA seulement si le VPS répond en IPv6.
Vérifier : `dig +short abc.tunnel.tritounet.fr` doit renvoyer l'IP du VPS.

## 2. Clé API OVH pour le certificat wildcard

Let's Encrypt ne délivre un certificat `*.tunnel.tritounet.fr` que par un
challenge DNS : Traefik crée un enregistrement TXT temporaire via l'API OVH.

Créer une clé sur <https://eu.api.ovh.com/createToken/> :

- **Validity** : `Unlimited`, sinon le renouvellement du certificat échouera ;
- **Rights** : `GET`, `POST`, `PUT` et `DELETE` sur `/domain/zone/tritounet.fr/*` ;
- **Restricted IPs** : l'IP du VPS (recommandé).

Noter l'application key, l'application secret et la consumer key : OVH ne les
affiche qu'une fois. Ne jamais les committer.

## 3. Resolver DNS-01 dans Traefik (Dokploy)

Dans Dokploy, ouvrir la configuration de Traefik (`traefik.yml`, menu Traefik /
Web Server selon la version) et ajouter un resolver à côté de `letsencrypt` :

```yaml
certificatesResolvers:
  letsencrypt-ovh:
    acme:
      email: ton-adresse@example.com
      storage: /etc/dokploy/traefik/dynamic/acme-ovh.json
      dnsChallenge:
        provider: ovh
        resolvers:
          - "1.1.1.1:53"
          - "8.8.8.8:53"
```

Puis donner au conteneur Traefik ces variables d'environnement (réglage
d'environnement de Traefik dans Dokploy) et le redémarrer :

```text
OVH_ENDPOINT=ovh-eu
OVH_APPLICATION_KEY=...
OVH_APPLICATION_SECRET=...
OVH_CONSUMER_KEY=...
```

## 4. Service Tritunnel

Dans Dokploy, créer un service **Docker Compose** pointant sur ce dépôt
(`docker-compose.yml` à la racine). Dans l'onglet Environment :

```text
TRITUNNEL_DOMAIN=tunnel.tritounet.fr
TRITUNNEL_TOKENS=<openssl rand -hex 32>
```

Ne pas ajouter de domaine dans l'onglet Domains : les labels Traefik du compose
gèrent le domaine et le wildcard. Déployer, puis vérifier :

```bash
curl https://tunnel.tritounet.fr/health          # {"status":"ok"}
curl -I https://nimporte.tunnel.tritounet.fr     # 404 « Tunnel not found » en HTTPS valide
```

Le premier certificat peut prendre une à deux minutes (propagation du TXT).
En cas d'échec, lire les logs du conteneur Traefik (`acme`, `ovh`).

**Page d'état** : `https://tunnel.tritounet.fr/` liste les tunnels ouverts (URL,
cible côté agent, cadenas si protégé par mot de passe, nombre de requêtes,
dernière visite). Le navigateur demande un identifiant : n'importe quel nom
d'utilisateur, et un des `TRITUNNEL_TOKENS` comme mot de passe. Même contenu en
JSON : `curl -H "Authorization: Bearer <token>" https://tunnel.tritounet.fr/api/v1/tunnels`.

## 5. Client dans le conteneur de la boucle agentique

Dans le Dockerfile de l'application agentique, copier le binaire depuis
l'image publiée par la CI :

```dockerfile
COPY --from=ghcr.io/tritounet1/tritunnel:latest /usr/local/bin/tritunnel /usr/local/bin/tritunnel
```

Le détail (MCP, mots de passe, fermeture automatique) est dans
[AGENT_INTEGRATION.md](AGENT_INTEGRATION.md).

Variables d'environnement du conteneur agentique :

```text
TRITUNNEL_SERVER=https://tunnel.tritounet.fr
TRITUNNEL_TOKEN=<un des TRITUNNEL_TOKENS>
```

Déclarer le serveur MCP dans l'application agentique :

- **stdio** : commande `tritunnel`, arguments `["mcp"]` ;
- **HTTP** : lancer `tritunnel mcp --listen 127.0.0.1:8765 --mcp-token <jeton>`
  et pointer le client MCP sur `http://127.0.0.1:8765/mcp` avec
  `Authorization: Bearer <jeton>`.

L'agent démarre son site (par exemple `npm run dev -- --port 5173`), puis appelle
`expose_port` avec `{"port": 5173, "subdomain": "monsite"}` et reçoit
`https://monsite.tunnel.tritounet.fr`. Le site peut écouter sur `127.0.0.1` :
le client tourne dans le même conteneur.

## Dépannage

| Symptôme | Cause probable |
| --- | --- |
| `the gateway refused the agent token` | `TRITUNNEL_TOKEN` absent des `TRITUNNEL_TOKENS` |
| 404 « Tunnel not found » | Aucun tunnel pour ce nom, ou l'agent s'est déconnecté |
| 502 « Local service unreachable » | Rien n'écoute sur le port local indiqué |
| Certificat invalide sur un sous-domaine | Resolver `letsencrypt-ovh` absent ou clés OVH incorrectes |
| `subdomain_taken` juste après une coupure réseau | L'ancienne connexion n'est pas encore expirée (moins d'une minute). Pendant une reconnexion le client réessaie seul ; au premier lancement, relancer un peu plus tard |
