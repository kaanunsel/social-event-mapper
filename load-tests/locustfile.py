import hashlib
import itertools
import json
import os
import random
import re
from locust import FastHttpUser, between, task


DISCOVER_COORDS = [
    (41.0766, 29.0434),  # Bebek
    (41.0422, 29.0083),  # Besiktas
    (40.9910, 29.0230),  # Kadikoy
    (41.0369, 28.9850),  # Taksim
    (41.0840, 29.0510),  # Hisarustu / Bogazici
    (41.1667, 29.0500),  # Sariyer
    (40.9845, 29.0255),  # Moda
    (41.0602, 28.9877),  # Sisli
]

USER_POOL_SIZE = 420
USER_PASSWORD = os.environ.get("LOADTEST_USER_PASSWORD", "LoadTest123!")
TOKENS_FILE = os.environ.get("LOADTEST_TOKENS_FILE", "/opt/sem-loadtest/tokens.json")

_PREMINTED_TOKENS = []
if TOKENS_FILE and os.path.isfile(TOKENS_FILE):
    try:
        with open(TOKENS_FILE, "r", encoding="utf-8") as fh:
            data = json.load(fh)
            if isinstance(data, list) and data:
                _PREMINTED_TOKENS = data
    except Exception:
        _PREMINTED_TOKENS = []

_POOL_LEN = len(_PREMINTED_TOKENS) if _PREMINTED_TOKENS else USER_POOL_SIZE
_PID_SEED = int(hashlib.sha256(str(os.getpid()).encode()).hexdigest()[:8], 16)
_user_counter = itertools.count(_PID_SEED % _POOL_LEN)

_JS_ASSET_RE = re.compile(r'src="(/assets/[^"]+\.js)"')
_CSS_ASSET_RE = re.compile(r'href="(/assets/[^"]+\.css)"')

_DISCOVERED_ASSETS = {"js": None, "css": None}


def _discover_spa_assets(client):
    """Fetch SPA index.html once per worker to discover versioned JS/CSS bundles."""
    if _DISCOVERED_ASSETS["js"] and _DISCOVERED_ASSETS["css"]:
        return
    with client.get("/", name="web GET /", catch_response=True) as resp:
        if resp.status_code == 200:
            body = resp.text or ""
            js_match = _JS_ASSET_RE.search(body)
            css_match = _CSS_ASSET_RE.search(body)
            if js_match:
                _DISCOVERED_ASSETS["js"] = js_match.group(1)
            if css_match:
                _DISCOVERED_ASSETS["css"] = css_match.group(1)
            resp.success()
        else:
            resp.failure(f"spa index HTTP {resp.status_code}")


class BrowserGuestUser(FastHttpUser):
    """Simulates unauthenticated web visitors loading the SPA, static assets, docs, and public map discovery."""

    weight = 4
    wait_time = between(0.15, 0.40)
    connection_timeout = 15.0
    network_timeout = 30.0

    def on_start(self):
        _discover_spa_assets(self.client)

    @task(5)
    def load_spa_html(self):
        self.client.get("/", name="web GET /")

    @task(4)
    def load_spa_css(self):
        css_path = _DISCOVERED_ASSETS.get("css")
        if css_path:
            self.client.get(
                css_path,
                headers={"Cache-Control": "no-cache"},
                name="web GET /assets/app.css",
            )
        else:
            self.client.get("/", name="web GET /")

    @task(3)
    def load_spa_js(self):
        js_path = _DISCOVERED_ASSETS.get("js")
        if js_path:
            self.client.get(
                js_path,
                headers={"Cache-Control": "no-cache"},
                name="web GET /assets/app.js",
            )
        else:
            self.client.get("/", name="web GET /")

    @task(3)
    def load_api_docs(self):
        self.client.get("/api/docs/", name="web GET /api/docs/")

    @task(4)
    def discover_public_events(self):
        lat, lon = random.choice(DISCOVER_COORDS)
        self.client.get(
            f"/api/events?lat={lat}&lon={lon}&radius_meters=15000",
            name="api GET /events (discover)",
        )

    @task(2)
    def list_categories(self):
        self.client.get("/api/categories", name="api GET /categories")


class AuthenticatedEventUser(FastHttpUser):
    """Simulates authenticated users browsing UI + read-heavy discovery/details/comments and primary-DB join/leave writes.

    When LOADTEST_TOKENS_FILE is supplied, users start with pre-authenticated HS256 JWTs
    so the bcrypt /api/auth/login endpoint is excluded from load measurements.
    """

    weight = 5
    wait_time = between(0.25, 0.65)
    connection_timeout = 15.0
    network_timeout = 30.0

    def on_start(self):
        slot = next(_user_counter) % _POOL_LEN
        self.token = None
        self.headers = {}
        self.public_event_ids = []
        self.protected_event_ids = []
        self.joined_events = set()
        self.requested_events = set()

        if _PREMINTED_TOKENS:
            entry = _PREMINTED_TOKENS[slot]
            self.username = entry["username"]
            self.token = entry["token"]
            self.headers = {"Authorization": f"Bearer {self.token}"}
        else:
            self.username = f"lt_user_{(slot % USER_POOL_SIZE) + 1:03d}"
            self._login_fallback()

        _discover_spa_assets(self.client)
        self._load_event_catalog()

    def _login_fallback(self):
        with self.client.post(
            "/api/auth/login",
            json={"username": self.username, "password": USER_PASSWORD},
            name="api POST /auth/login",
            catch_response=True,
        ) as resp:
            if resp.status_code == 200:
                data = resp.json()
                token = data.get("access_token")
                if token:
                    self.token = token
                    self.headers = {"Authorization": f"Bearer {token}"}
                    resp.success()
                else:
                    resp.failure("missing access_token in login response")
            else:
                resp.failure(f"login HTTP {resp.status_code}")

    def _load_event_catalog(self):
        with self.client.get(
            "/api/events?lat=41.0422&lon=29.0083&radius_meters=30000&limit=50",
            headers=self.headers,
            name="api GET /events (discover)",
            catch_response=True,
        ) as resp:
            if resp.status_code == 200:
                items = resp.json().get("items") or []
                self.public_event_ids = [
                    it["id"] for it in items if it.get("privacy_level") == "PUBLIC"
                ]
                self.protected_event_ids = [
                    it["id"] for it in items if it.get("privacy_level") == "PROTECTED"
                ]
                resp.success()
            else:
                resp.failure(f"catalog HTTP {resp.status_code}")

    @task(6)
    def discover_nearby_events(self):
        lat, lon = random.choice(DISCOVER_COORDS)
        self.client.get(
            f"/api/events?lat={lat}&lon={lon}&radius_meters=15000",
            headers=self.headers,
            name="api GET /events (discover)",
        )

    @task(4)
    def view_event_detail(self):
        all_ids = self.public_event_ids + self.protected_event_ids
        if not all_ids:
            self._load_event_catalog()
            return
        eid = random.choice(all_ids)
        self.client.get(
            f"/api/events/{eid}",
            headers=self.headers,
            name="api GET /events/:id (detail)",
        )

    @task(3)
    def view_event_comments(self):
        all_ids = self.public_event_ids + self.protected_event_ids
        if not all_ids:
            self._load_event_catalog()
            return
        eid = random.choice(all_ids)
        self.client.get(
            f"/api/events/{eid}/comments",
            headers=self.headers,
            name="api GET /events/:id/comments",
        )

    @task(2)
    def check_notifications(self):
        if self.token:
            self.client.get(
                "/api/me/notifications",
                headers=self.headers,
                name="api GET /me/notifications",
            )
        else:
            self.client.get("/api/categories", name="api GET /categories")

    @task(1)
    def list_categories(self):
        self.client.get("/api/categories", name="api GET /categories")

    @task(2)
    def load_spa_shell(self):
        self.client.get("/", name="web GET /")
        css_path = _DISCOVERED_ASSETS.get("css")
        if css_path:
            self.client.get(
                css_path,
                headers={"Cache-Control": "no-cache"},
                name="web GET /assets/app.css",
            )

    @task(2)
    def protected_join_request_workflow(self):
        if not self.token or not self.protected_event_ids:
            return
        eid = random.choice(self.protected_event_ids)
        if eid in self.requested_events:
            with self.client.delete(
                f"/api/events/{eid}/join-requests/me",
                headers=self.headers,
                name="api DELETE /events/:id/join-requests/me",
                catch_response=True,
            ) as resp:
                if resp.status_code in (200, 204, 404, 409):
                    self.requested_events.discard(eid)
                    resp.success()
                else:
                    resp.failure(f"cancel join-request HTTP {resp.status_code}")
        else:
            with self.client.post(
                f"/api/events/{eid}/join-request",
                json={"message": "Would love to join this event!"},
                headers=self.headers,
                name="api POST /events/:id/join-request",
                catch_response=True,
            ) as resp:
                if resp.status_code in (200, 201, 409):
                    self.requested_events.add(eid)
                    resp.success()
                else:
                    resp.failure(f"join-request HTTP {resp.status_code}")

    @task(2)
    def public_join_leave_workflow(self):
        if not self.token or not self.public_event_ids:
            return
        eid = random.choice(self.public_event_ids)
        if eid in self.joined_events:
            with self.client.patch(
                f"/api/events/{eid}/leave",
                headers=self.headers,
                name="api PATCH /events/:id/leave",
                catch_response=True,
            ) as resp:
                if resp.status_code in (200, 204, 404, 409):
                    self.joined_events.discard(eid)
                    resp.success()
                else:
                    resp.failure(f"leave HTTP {resp.status_code}")
        else:
            with self.client.post(
                f"/api/events/{eid}/join",
                headers=self.headers,
                name="api POST /events/:id/join",
                catch_response=True,
            ) as resp:
                if resp.status_code in (200, 201, 409):
                    self.joined_events.add(eid)
                    resp.success()
                else:
                    resp.failure(f"join HTTP {resp.status_code}")
