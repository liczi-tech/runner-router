#!/usr/bin/env python3
"""Create runner-router's GitHub App from a manifest: one click on GitHub, no form to fill in.

    python3 create-github-app.py --org YOUR_ORG [--scope repository|organization] [--name NAME]

Serves a local page whose button posts the App manifest to GitHub. After you click "Create",
GitHub redirects back here, and this script exchanges the one-time code for the App's ID and
private key. It writes them to ~/.runner-router/ (github-app.pem and github-app.json, mode 0600: outside
any git checkout)
and prints only the App's ID, slug and permissions. Then install the App:
  - repository scope: on exactly the repositories the router may steer;
  - organization scope: on the organization (all repositories or the managed ones).

Permissions (the router narrows each token to what its configuration uses):
  - Actions: read and write. It reads runs and jobs; write lets it re-run runs GitHub refused
    on GitHub-hosted runners and re-route stuck runs (only while REROUTE=true).
  - Variables: read and write, a repository permission (`actions_variables`) for
    VARIABLE_SCOPE=repository, an organization one (`organization_actions_variables`) otherwise.
No webhook. Standard library only.
"""
import argparse
import html
import json
import os
import threading
import urllib.request
import webbrowser
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse


p = argparse.ArgumentParser(description=__doc__.split("\n")[0])
p.add_argument("--org", required=True, help="the GitHub organization")
p.add_argument("--scope", choices=["repository", "organization"], default="repository",
               help="VARIABLE_SCOPE the router will run with (default: repository)")
p.add_argument("--name", default=None, help="the App's name (default: <org>-runner-router)")
p.add_argument("--port", type=int, default=18765)
p.add_argument("--out", default=os.path.expanduser("~/.runner-router"),
               help="where to write github-app.pem and github-app.json (default: ~/.runner-router)")
args = p.parse_args()

variables = "actions_variables" if args.scope == "repository" else "organization_actions_variables"
manifest = {
    "name": args.name or f"{args.org}-runner-router",
    "url": "https://github.com/liczi-tech/runner-router",
    "description": f"runner-router ({args.scope} scope): points RUNS_ON at the first runner pool with room.",
    "hook_attributes": {"url": "https://github.com/liczi-tech/runner-router", "active": False},
    "redirect_url": f"http://127.0.0.1:{args.port}/callback",
    "public": False,
    "default_permissions": {variables: "write", "actions": "write"},
    "default_events": [],
}

PAGE = """<!doctype html><meta charset=utf-8><title>Create {name}</title>
<body style="font:16px system-ui;max-width:42rem;margin:3rem auto">
<h1>Create the GitHub App <code>{name}</code></h1>
<p>Organization <b>{org}</b>. Permissions: <b>Actions: read and write</b>, <b>{vars}: read and write</b>.
No webhook.</p>
<form action="https://github.com/organizations/{org}/settings/apps/new" method="post">
<input type="hidden" name="manifest" value="{manifest}">
<button style="font-size:1.2rem;padding:.6rem 1.2rem">Create on GitHub</button></form>"""

done = threading.Event()


class Handler(BaseHTTPRequestHandler):
    def log_message(self, format, *args):
        pass

    def reply(self, body, status=200):
        self.send_response(status)
        self.send_header("Content-Type", "text/html; charset=utf-8")
        self.end_headers()
        self.wfile.write(body.encode())

    def do_GET(self):
        u = urlparse(self.path)
        if u.path == "/":
            self.reply(PAGE.format(name=html.escape(str(manifest["name"])), org=html.escape(args.org),
                                   vars=variables, manifest=html.escape(json.dumps(manifest), quote=True)))
            return
        if u.path != "/callback":
            self.reply("not found", 404)
            return
        code = parse_qs(u.query).get("code", [""])[0]
        req = urllib.request.Request(f"https://api.github.com/app-manifests/{code}/conversions", method="POST",
                                     headers={"Accept": "application/vnd.github+json"})
        with urllib.request.urlopen(req) as r:
            app = json.load(r)
        os.makedirs(args.out, exist_ok=True)
        for name, content in (("github-app.pem", app["pem"]), ("github-app.json", json.dumps(app))):
            fd = os.open(os.path.join(args.out, name), os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, "w") as f:
                f.write(content)
        slug = html.escape(app["slug"])
        self.reply(f"<p>App <b>{slug}</b> created (ID {app['id']}).</p>"
                   f"<p><a href='https://github.com/apps/{slug}/installations/new'>Install it</a>"
                   " on the repositories the router may steer.</p>")
        print(f"created App {app['slug']} (GITHUB_APP_ID={app['id']}), permissions {app.get('permissions')}")
        print(f"private key: {os.path.join(args.out, 'github-app.pem')} (mode 0600; never paste it anywhere)")
        print(f"install: https://github.com/apps/{app['slug']}/installations/new")
        print(f"then: gh api orgs/{args.org}/installations --jq '.installations[] | select(.app_slug==\"{app['slug']}\") | .id'"
              "   # GITHUB_APP_INSTALLATION_ID")
        done.set()


server = HTTPServer(("127.0.0.1", args.port), Handler)
threading.Thread(target=server.serve_forever, daemon=True).start()
url = f"http://127.0.0.1:{args.port}/"
print(f"open {url} and click 'Create on GitHub'", flush=True)
webbrowser.open(url)
done.wait()
server.shutdown()
