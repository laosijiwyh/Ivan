const form = document.getElementById("loginForm");
const errorEl = document.getElementById("loginError");

form?.addEventListener("submit", async (event) => {
  event.preventDefault();
  errorEl.textContent = "";

  const formData = new FormData(form);
  const payload = {
    username: formData.get("username"),
    password: formData.get("password"),
  };

  const response = await fetch("/api/login", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });

  if (!response.ok) {
    errorEl.textContent = "登录失败，请检查用户名或密码。";
    return;
  }

  window.location.href = "/";
});
