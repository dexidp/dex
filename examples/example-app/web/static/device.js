(function() {
    const verificationURL = document.getElementById("verification-url")?.textContent;
    const userCode = document.getElementById("user-code")?.textContent;
    const statusText = document.getElementById("status-text");
    const errorMessage = document.getElementById("error-message");
    const openAuthBtn = document.getElementById("open-auth-btn");

    openAuthBtn?.addEventListener("click", () => {
        if (verificationURL && userCode) {
            const url = verificationURL + "?user_code=" + encodeURIComponent(userCode);
            window.open(url, "_blank", "width=600,height=800");
        }
    });

    // The app polls the provider itself; this only asks the app how it went.
    const timer = setInterval(checkStatus, 2000);

    async function checkStatus() {
        try {
            const response = await fetch('/device/poll', {method: 'POST'});
            const data = await response.json();

            if (!response.ok) {
                clearInterval(timer);
                showError(data.error_description || data.error || 'Unknown error');
            } else if (data.status === 'complete') {
                clearInterval(timer);
                statusText.textContent = "Authentication successful! Redirecting...";
                window.location.href = '/device/result';
            }
        } catch (error) {
            console.error('Polling error:', error);
        }
    }

    function showError(message) {
        errorMessage.textContent = message;
        errorMessage.style.display = 'block';
        statusText.style.display = 'none';
    }
})();
