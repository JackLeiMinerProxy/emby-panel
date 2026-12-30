/* Emby 用户管理面板前端交互（htmx + Bootstrap5，无框架打包） */
(function () {
  "use strict";

  /* ---- htmx：4xx/5xx 也交换响应体（后端返回 error_frag 错误片段） ---- */
  if (window.htmx) {
    htmx.config.responseHandling = [
      { code: "204", swap: false },
      { code: "[23]..", swap: true },
      { code: "[45]..", swap: true, error: true }
    ];
  }

  /* ---- 公告弹窗队列：先站外后站内；must_read 滚动到底才能关闭 ---- */
  function initAnnounceQueue(root) {
    var queue = root.querySelector("#announce-queue");
    if (!queue) return;
    var csrf = queue.getAttribute("data-csrf") || "";
    var modals = Array.prototype.slice.call(queue.querySelectorAll(".announce-modal"));
    var idx = 0;

    function showNext() {
      if (idx >= modals.length) return;
      var el = modals[idx];
      var mustRead = el.getAttribute("data-mustread") === "1";
      var body = el.querySelector(".modal-body");
      var closeBtn = el.querySelector(".announce-close");
      var hint = el.querySelector(".announce-hint");
      var modal = new bootstrap.Modal(el, { backdrop: "static", keyboard: false });

      function checkScroll() {
        // 内容不足一屏（无需滚动）视为已读完；否则必须滚动到底部
        if (body.scrollHeight <= body.clientHeight + 2 ||
            body.scrollTop + body.clientHeight >= body.scrollHeight - 2) {
          closeBtn.disabled = false;
          if (hint) hint.textContent = "已阅读完毕，可以关闭";
        }
      }
      if (mustRead) {
        closeBtn.disabled = true;
        body.addEventListener("scroll", checkScroll);
        // 弹窗完全显示后再判定（此时布局尺寸才准确）
        el.addEventListener("shown.bs.modal", checkScroll, { once: true });
      }

      closeBtn.addEventListener("click", function () {
        var kind = el.getAttribute("data-kind");
        var version = el.getAttribute("data-version");
        // 关闭后由后端写入阅读记录（后端校验版本，不能只靠前端标记）
        fetch("/announcements/read", {
          method: "POST",
          headers: {
            "Content-Type": "application/x-www-form-urlencoded",
            "X-CSRF-Token": csrf
          },
          body: "kind=" + encodeURIComponent(kind) + "&version=" + encodeURIComponent(version)
        }).then(function (resp) {
          if (resp.status === 409) { window.location.reload(); return; } // 版本已更新
          modal.hide();
          idx += 1;
          showNext();
        }).catch(function () {
          modal.hide();
          idx += 1;
          showNext();
        });
      });
      modal.show();
    }
    showNext();
  }

  document.body.addEventListener("htmx:afterSwap", function (evt) {
    if (evt.detail.target && evt.detail.target.id === "announce-slot") {
      initAnnounceQueue(evt.detail.target);
    }
  });

  /* ---- 全选 / 反选（data-check-all 组名 → data-check-group 成员） ---- */
  document.body.addEventListener("change", function (evt) {
    var t = evt.target;
    if (t.matches && t.matches("[data-check-all]")) {
      var group = t.getAttribute("data-check-all");
      document.querySelectorAll('[data-check-group="' + group + '"]').forEach(function (cb) {
        cb.checked = t.checked;
      });
    }
  });

  /* ---- 复制文本（卡密生成结果） ---- */
  document.body.addEventListener("click", function (evt) {
    var btn = evt.target.closest ? evt.target.closest("[data-copy-target]") : null;
    if (!btn) return;
    var src = document.querySelector(btn.getAttribute("data-copy-target"));
    if (!src) return;
    var text = src.value !== undefined ? src.value : src.textContent;
    function done() {
      var old = btn.textContent;
      btn.textContent = "已复制";
      setTimeout(function () { btn.textContent = old; }, 1500);
    }
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(done).catch(function () { fallback(); });
    } else { fallback(); }
    function fallback() {
      if (src.select) { src.select(); document.execCommand("copy"); done(); }
    }
  });

  /* ---- 续费预设天数快捷填充 ---- */
  document.body.addEventListener("click", function (evt) {
    var btn = evt.target.closest ? evt.target.closest("[data-fill-days]") : null;
    if (!btn) return;
    var input = document.getElementById(btn.getAttribute("data-fill-target"));
    if (input) input.value = btn.getAttribute("data-fill-days");
  });

  /* ---- 卡密生成：预设与自定义二选一联动 ---- */
  document.body.addEventListener("change", function (evt) {
    var t = evt.target;
    if (t.classList && t.classList.contains("preset-radio")) {
      var custom = document.getElementById("custom-days");
      if (!custom) return;
      if (t.value === "") { custom.focus(); } else { custom.value = ""; }
    }
    if (t.id === "custom-days" && t.value !== "") {
      var radio = document.getElementById("preset-custom");
      if (radio) radio.checked = true;
    }
  });

  /* ---- 导出用户 CSV：高危开关二次确认（后端同样强制校验） ---- */
  document.body.addEventListener("change", function (evt) {
    if (evt.target.id === "exp-plain") {
      var box = document.getElementById("export-plain-confirm");
      if (box) box.classList.toggle("d-none", !evt.target.checked);
    }
  });
  document.body.addEventListener("submit", function (evt) {
    var form = evt.target;
    if (form.id !== "export-users-form") return;
    var plain = form.querySelector("#exp-plain");
    var hash = form.querySelector("#exp-hash");
    if (plain && plain.checked) {
      var confirmInput = form.querySelector('[name="confirm_text"]');
      var warn = document.getElementById("export-confirm-warn");
      if (!confirmInput || confirmInput.value.trim() !== "确认解密导出") {
        evt.preventDefault();
        if (warn) warn.classList.remove("d-none");
        return;
      }
      if (warn) warn.classList.add("d-none");
    }
    if (hash && hash.checked) {
      if (!window.confirm("确认导出本地 bcrypt 密码哈希？该操作将记入审计日志。")) {
        evt.preventDefault();
      }
    }
  });

  /* ---- 移动端侧栏抽屉（桌面侧栏常显，小屏按钮开合） ---- */
  document.body.addEventListener("click", function (evt) {
    var t = evt.target;
    if (t.closest && t.closest(".sidebar-toggle")) {
      document.body.classList.add("sidebar-open");
      var bd = document.querySelector(".sidebar-backdrop");
      if (bd) bd.classList.remove("d-none");
      return;
    }
    if (t.classList && t.classList.contains("sidebar-backdrop")) {
      document.body.classList.remove("sidebar-open");
      t.classList.add("d-none");
    }
  });

  /* ---- 认证页密码显示/隐藏 ---- */
  document.body.addEventListener("click", function (evt) {
    var btn = evt.target.closest ? evt.target.closest("[data-toggle-password]") : null;
    if (!btn) return;
    var input = document.getElementById(btn.getAttribute("data-toggle-password"));
    if (input) input.type = input.type === "password" ? "text" : "password";
  });

  /* ---- 侧栏当前页高亮（按路径匹配，整页导航时生效） ---- */
  (function () {
    var path = window.location.pathname;
    document.querySelectorAll(".side-link").forEach(function (a) {
      var href = a.getAttribute("href");
      if (!href) return;
      var exact = path === href;
      var prefix = href !== "/admin" && href !== "/me" && path.indexOf(href + "/") === 0;
      if (exact || prefix) a.classList.add("active");
    });
  })();

  /* ---- 精致化：htmx 顶部加载指示条（并发请求计数） ---- */
  (function () {
    var bar = document.createElement("div");
    bar.id = "htmx-bar";
    document.body.appendChild(bar);
    var pending = 0;
    var timer = null;
    document.body.addEventListener("htmx:beforeRequest", function () {
      pending += 1;
      if (timer) { clearTimeout(timer); timer = null; }
      bar.classList.remove("done");
      bar.classList.add("on");
    });
    document.body.addEventListener("htmx:afterRequest", function () {
      pending = Math.max(0, pending - 1);
      if (pending > 0) return;
      bar.classList.add("done");
      timer = setTimeout(function () {
        bar.classList.remove("on", "done");
        timer = null;
      }, 380);
    });
  })();

  /* ---- 精致化：顶栏滚动后加浅阴影 ---- */
  (function () {
    var tb = document.querySelector(".app-topbar") || document.querySelector(".guest-nav");
    if (!tb) return;
    function onScroll() { tb.classList.toggle("scrolled", window.scrollY > 4); }
    window.addEventListener("scroll", onScroll, { passive: true });
    onScroll();
  })();
})();