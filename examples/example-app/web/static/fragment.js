// The implicit and hybrid flows answer in the URL fragment, which the browser
// does not send to the server, so this page posts it there.
(function () {
    var status = document.getElementById("fragment-status");
    var params = new URLSearchParams(window.location.hash.slice(1));
    if (!params.toString()) {
        status.textContent = "This URL carries no authorization response.";
        return;
    }

    var form = document.createElement("form");
    form.method = "post";
    form.action = status.dataset.action;
    params.forEach(function (value, name) {
        var input = document.createElement("input");
        input.type = "hidden";
        input.name = name;
        input.value = value;
        form.appendChild(input);
    });
    document.body.appendChild(form);

    // Keep the tokens out of the browser's history.
    window.history.replaceState(null, "", window.location.pathname);
    // A parameter named "submit" would shadow form.submit.
    HTMLFormElement.prototype.submit.call(form);
})();
