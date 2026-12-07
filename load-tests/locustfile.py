import itertools
import os
import random
from locust import HttpUser, task, between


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
USER_PASSWORD = "LoadTest123!"
_user_counter = itertools.count((os.getpid() * 103) % USER_POOL_SIZE)


class BrowserGuestUser(HttpUser):
    """Simulates unauthenticated web visitors loading the SPA, docs, and map discovery."""

    weight = 2
    wait_time = between(0.2, 0.6)

    @task(4)
    def load_spa(self):
        self.client.get("/", name="web GET /")

    @task(3)
    def discover_public_events(self):
        lat, lon = random.choice(DISCOVER_COORDS)
        self.client.get(
            f"/api/events?lat={lat}&lon={lon}&radius_meters=15000",
            name="api GET /events (discover)",
        )

    @task(1)
    def load_api_docs(self):
        self.client.get("/api/docs/", name="web GET /api/docs/")

    @task(1)
    def list_categories(self):
        self.client.get("/api/categories", name="api GET /categories")


class AuthenticatedEventUser(HttpUser):
    """Simulates authenticated Social Event Mapper users discovering, viewing, and joining events."""

    weight = 5
    wait_time = between(0.15, 0.45)

    def on_start(self):
        idx = (next(_user_counter) % USER_POOL_SIZE) + 1
        self.username = f"lt_user_{idx:03d}"
        self.token = None
        self.headers = {}
        self.public_event_ids = []
        self.protected_event_ids = []
        self.joined_events = set()
        self.requested_events = set()
        self._login()
        self._load_event_catalog()

    def _login(self):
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
                if resp.status_code in (200, 204, 404):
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
                if resp.status_code in (200, 201):
                    self.requested_events.add(eid)
                    resp.success()
                elif resp.status_code == 409:
                    self.requested_events.add(eid)
                    resp.success()
                else:
                    resp.failure(f"join-request HTTP {resp.status_code}")

    @task(3)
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
                if resp.status_code in (200, 201):
                    self.joined_events.add(eid)
                    resp.success()
                elif resp.status_code == 409:
                    self.joined_events.add(eid)
                    resp.success()
                else:
                    resp.failure(f"join HTTP {resp.status_code}")

    @task(2)
    def check_notifications_and_categories(self):
        if self.token:
            self.client.get(
                "/api/me/notifications",
                headers=self.headers,
                name="api GET /me/notifications",
            )
        else:
            self.client.get("/api/categories", name="api GET /categories")
