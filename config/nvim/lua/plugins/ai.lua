return {
	{
		"pwntester/octo.nvim",
		dependencies = {
			"nvim-lua/plenary.nvim",
			"nvim-telescope/telescope.nvim",
			"nvim-tree/nvim-web-devicons",
		},
		cmd = { "Octo", "Review" },
		config = function()
			require("octo").setup({ picker = "telescope" })
			vim.treesitter.language.register("markdown", "octo")
		end,
	},
}
