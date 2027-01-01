(function() {
    const crossClientInput = document.getElementById("cross_client_input");
    const crossClientList = document.getElementById("cross-client-list");
    const addClientBtn = document.getElementById("add-cross-client");
    const scopesList = document.getElementById("scopes-list");
    const customScopeInput = document.getElementById("custom_scope_input");
    const addCustomScopeBtn = document.getElementById("add-custom-scope");

    function addCrossClient(value) {
        const trimmed = value.trim();
        if (!trimmed) return;

        const chip = document.createElement("div");
        chip.className = "chip";

        const text = document.createElement("span");
        text.textContent = trimmed;

        const hidden = document.createElement("input");
        hidden.type = "hidden";
        hidden.name = "cross_client";
        hidden.value = trimmed;

        const remove = document.createElement("button");
        remove.type = "button";
        remove.setAttribute("aria-label", "Remove");
        remove.textContent = "×";
        remove.onclick = () => chip.remove();

        chip.append(text, hidden, remove);
        crossClientList.appendChild(chip);
    }

    function addCustomScope(scope) {
        const trimmed = scope.trim();
        if (!trimmed || !scopesList) return;

        // Check if scope already exists
        const existingCheckboxes = scopesList.querySelectorAll('input[type="checkbox"]');
        for (const cb of existingCheckboxes) {
            if (cb.value === trimmed) {
                cb.checked = true;
                return;
            }
        }

        // Add new scope checkbox
        const scopeItem = document.createElement("div");
        scopeItem.className = "scope-item";

        const checkbox = document.createElement("input");
        checkbox.type = "checkbox";
        checkbox.name = "extra_scopes";
        checkbox.value = trimmed;
        checkbox.id = "scope_custom_" + trimmed;
        checkbox.checked = true;

        const label = document.createElement("label");
        label.htmlFor = checkbox.id;
        label.textContent = trimmed;

        scopeItem.append(checkbox, label);
        scopesList.appendChild(scopeItem);
    }

    addClientBtn?.addEventListener("click", () => {
        addCrossClient(crossClientInput.value);
        crossClientInput.value = "";
        crossClientInput.focus();
    });

    crossClientInput?.addEventListener("keydown", (e) => {
        if (e.key === "Enter") {
            e.preventDefault();
            addCrossClient(crossClientInput.value);
            crossClientInput.value = "";
        }
    });

    addCustomScopeBtn?.addEventListener("click", () => {
        addCustomScope(customScopeInput.value);
        customScopeInput.value = "";
        customScopeInput.focus();
    });

    customScopeInput?.addEventListener("keydown", (e) => {
        if (e.key === "Enter") {
            e.preventDefault();
            addCustomScope(customScopeInput.value);
            customScopeInput.value = "";
        }
    });

    // Scope pickers on the flow forms take custom scopes too.
    document.querySelectorAll(".add-custom-scope").forEach(function (btn) {
        var wrap = btn.closest(".form-control");
        var input = wrap && wrap.querySelector(".custom-scope-input");
        var list = wrap && wrap.querySelector(".scopes-list");
        if (!input || !list) return;

        var add = function () {
            var value = input.value.trim();
            if (!value) return;

            // Compare values: a scope may hold characters a selector would not.
            var existing = Array.from(list.querySelectorAll("input")).find(function (box) {
                return box.value === value;
            });
            if (existing) {
                existing.checked = true;
            } else {
                var item = document.createElement("div");
                item.className = "scope-item";
                var box = document.createElement("input");
                box.type = "checkbox";
                box.name = "scopes";
                box.value = value;
                box.checked = true;
                box.id = "scope_custom_" + value;
                var label = document.createElement("label");
                label.htmlFor = box.id;
                label.textContent = value;
                item.append(box, label);
                list.appendChild(item);
            }
            input.value = "";
            input.focus();
        };

        btn.addEventListener("click", add);
        input.addEventListener("keydown", function (e) {
            if (e.key === "Enter") {
                e.preventDefault();
                add();
            }
        });
    });

    // Device Grant Login Handler
    const deviceForm = document.getElementById("device-form");
    const deviceGrantBtn = document.getElementById("device-grant-btn");
    deviceForm?.addEventListener("submit", async (event) => {
        event.preventDefault();
        deviceGrantBtn.disabled = true;
        deviceGrantBtn.textContent = "Loading...";

        try {
            const formData = new FormData(deviceForm);

            // Get selected scopes
            const scopes = formData.getAll("extra_scopes");

            // Get cross-client values
            const crossClients = formData.getAll("cross_client");

            // Initiate device flow with options
            const response = await fetch('/device/login', {
                method: 'POST',
                headers: {
                    'Content-Type': 'application/json',
                },
                body: JSON.stringify({
                    scopes: scopes,
                    cross_clients: crossClients
                })
            });

            if (response.ok) {
                // Redirect to device flow page
                window.location.href = '/device';
            } else {
                const errorText = await response.text();
                alert('Failed to start device flow: ' + errorText);
            }
        } catch (error) {
            alert('Error starting device flow: ' + error.message);
        } finally {
            deviceGrantBtn.disabled = false;
            deviceGrantBtn.textContent = "Run device code";
        }
    });
})();


// JSON syntax highlighting. Claims and API responses are read, not skimmed:
// telling a key from a value from a number is most of what makes a blob of
// JSON legible at a glance.
(function () {
    function escapeHTML(text) {
        return text.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
    }

    function highlight(text) {
        return escapeHTML(text).replace(
            /("(\\u[\da-fA-F]{4}|\\[^u]|[^\\"])*"(\s*:)?|\b(true|false|null)\b|-?\b\d+(\.\d+)?([eE][+-]?\d+)?\b)/g,
            function (match) {
                var cls = "json-number";
                if (/^"/.test(match)) {
                    cls = /:$/.test(match) ? "json-key" : "json-string";
                } else if (/true|false/.test(match)) {
                    cls = "json-boolean";
                } else if (/null/.test(match)) {
                    cls = "json-null";
                }
                return '<span class="' + cls + '">' + match + "</span>";
            },
        );
    }

    document.querySelectorAll("pre.json").forEach(function (el) {
        var text = el.textContent;
        try {
            // Reject anything that is not JSON rather than colouring it wrongly:
            // these blocks also carry error text from the provider.
            JSON.parse(text);
        } catch (e) {
            return;
        }
        el.innerHTML = highlight(text);
    });

    // A JWT is three base64 segments; colouring the dots apart is enough to see
    // where the header ends and the signature begins.
    document.querySelectorAll("pre.token[data-jwt]").forEach(function (el) {
        var parts = el.textContent.trim().split(".");
        if (parts.length !== 3) return;
        el.innerHTML =
            '<span class="jwt-header">' + escapeHTML(parts[0]) + "</span>." +
            '<span class="jwt-payload">' + escapeHTML(parts[1]) + "</span>." +
            '<span class="jwt-signature">' + escapeHTML(parts[2]) + "</span>";
    });
})();

// "Use my access token" and friends fill the field they sit under, so trying a
// tool against a different one of your tokens is a click rather than a paste.
document.querySelectorAll(".fill-token").forEach(function (btn) {
    btn.addEventListener("click", function () {
        var control = btn.closest(".form-control");
        var field = control && control.querySelector("textarea");
        if (!field) return;
        field.value = btn.getAttribute("data-token");
        field.focus();
    });
});

// List fields (redirect URIs, trusted peers, allowed connectors) are lists in
// the API, so the form collects them as one value each rather than as lines of
// text somebody has to split.
document.querySelectorAll(".chip-add").forEach(function (btn) {
    var control = btn.closest(".form-control");
    var list = control && control.querySelector(".chips");
    var input = control && control.querySelector(".chip-input");
    if (!list || !input) return;

    var add = function () {
        var value = input.value.trim();
        if (!value) return;

        var chip = document.createElement("span");
        chip.className = "chip";

        var text = document.createElement("span");
        text.textContent = value;

        var hidden = document.createElement("input");
        hidden.type = "hidden";
        hidden.name = list.getAttribute("data-name");
        hidden.value = value;

        var remove = document.createElement("button");
        remove.type = "button";
        remove.className = "chip-remove";
        remove.setAttribute("aria-label", "Remove");
        remove.textContent = "×";
        remove.addEventListener("click", function () { chip.remove(); });

        chip.append(text, hidden, remove);
        list.appendChild(chip);
        input.value = "";
        input.focus();
    };

    btn.addEventListener("click", add);
    input.addEventListener("keydown", function (e) {
        if (e.key === "Enter") {
            e.preventDefault();
            add();
        }
    });
});

document.querySelectorAll(".chip-remove").forEach(function (btn) {
    btn.addEventListener("click", function () {
        var chip = btn.closest(".chip");
        if (chip) chip.remove();
    });
});

// Back-channel logout arrives over an event stream rather than on the next page
// load, because when it arrives is the whole point: a push that only surfaces
// when you reload is indistinguishable from the prompt=none check.
//
// Every flow page has the card, and a browser allows six connections per host,
// so only the visible tab holds a stream. Nothing is missed: the server sends
// the notice again to a stream that connects after the logout.
(function () {
    if (!window.EventSource) return;

    // Only while there is a sign-in for the notice to end.
    const card = document.getElementById("signed-in-card");
    if (!card) return;

    let stream = null;
    function close() {
        stream?.close();
        stream = null;
    }
    function sync() {
        if (document.hidden || !card.isConnected) {
            close();
        } else if (!stream) {
            stream = new EventSource("/events");
            stream.addEventListener("backchannel-logout", signedOutByDex);
        }
    }
    document.addEventListener("visibilitychange", sync);
    // Also around the back/forward cache, where a page is kept rather than closed.
    window.addEventListener("pagehide", close);
    window.addEventListener("pageshow", sync);
    sync();

    function signedOutByDex(event) {
        let notice = {};
        try {
            notice = JSON.parse(event.data);
        } catch (e) {
            return;
        }

        const signedOut = document.getElementById("signed-out-card");
        if (!signedOut || !card.isConnected) return;

        // The session is over, so the page must stop showing one.
        card.remove();
        signedOut.removeAttribute("hidden");
        close();

        const banner = document.createElement("section");
        banner.className = "card banner";
        banner.setAttribute("role", "alert");

        const head = document.createElement("div");
        head.className = "section-head";
        const title = document.createElement("h2");
        title.textContent = "Signed out by back-channel logout";
        const dismiss = document.createElement("button");
        dismiss.type = "button";
        dismiss.className = "button";
        dismiss.textContent = "Dismiss";
        dismiss.addEventListener("click", () => banner.remove());
        head.append(title, dismiss);

        const hint = document.createElement("p");
        hint.className = "hint";
        const at = notice.at ? new Date(notice.at).toLocaleTimeString() : "just now";
        hint.textContent = "dex sent a logout token at " + at + (notice.sid ? ", session " + notice.sid : "") + ".";

        banner.append(head, hint);
        signedOut.before(banner);
    }
})();

// On a narrow screen the navigation is one scrolling row: bring the current
// item into view.
(function () {
    var nav = document.querySelector(".nav");
    var current = nav && nav.querySelector('[aria-current="page"]');
    if (current && nav.scrollWidth > nav.clientWidth) nav.scrollLeft = current.offsetLeft - 40;
})();

// Forms that destroy something say what before they are sent. {name} in the
// question stands for the value of that field.
document.addEventListener("submit", function (event) {
    var question = event.target.dataset.confirm;
    if (!question) return;
    question = question.replace(/\{(\w+)\}/g, function (_, name) {
        var field = event.target.elements[name];
        return field ? field.value : name;
    });
    if (!window.confirm(question)) event.preventDefault();
});

// A field that does not apply while a box is ticked is disabled, so it is not sent.
document.querySelectorAll("[data-off-when]").forEach(function (field) {
    var box = document.getElementById(field.dataset.offWhen);
    var sync = function () { field.disabled = box.checked; };
    box.addEventListener("change", sync);
    sync();
});

// An outcome carried in the address is shown once: a reload must not repeat it.
(function () {
    var url = new URL(window.location.href);
    if (!url.pathname.startsWith("/admin")) return;
    if (!url.searchParams.has("notice") && !url.searchParams.has("error")) return;
    url.searchParams.delete("notice");
    url.searchParams.delete("error");
    window.history.replaceState(null, "", url);
})();
